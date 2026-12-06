package telemetry

import (
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
)

func TestTranscodingReferenceAcrossPlaybackReports(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return base }

	// report feeds one playback observation as the gateway emits it:
	// PlaySessionID carries the conversion id only when the client reported
	// it and it is recognized, so an omitted id arrives empty.
	const session, item = "token-hash", "item-1"
	report := func(eventName, playSessionID string) {
		r.handle(observe.Event{
			Kind: observe.KindPlayback, Outcome: observe.OutcomeOK, RouteClass: observe.RoutePlayback, At: r.now(),
			SessionID: session, UserID: "u1", Username: "alice", Device: "web", ItemID: item, PlaybackEvent: eventName, PlaySessionID: playSessionID,
		})
	}
	reference := func() *TranscodingReference {
		for _, p := range r.ActivePlaybacks() {
			if p.SessionID == session && p.ItemID == item {
				return p.Transcoding
			}
		}
		return nil
	}
	job := func() string {
		if ref := reference(); ref != nil {
			return ref.JobID
		}
		return ""
	}

	wantJob := func(want string) {
		t.Helper()
		if got := job(); got != want {
			t.Fatalf("reference job = %q, want %q", got, want)
		}
	}
	wantNone := func() {
		t.Helper()
		if reference() != nil {
			t.Fatalf("reference = %+v, want none", reference())
		}
	}

	// The first report of a converted playback carries the conversion id.
	report(observe.PlaybackPlaying, "eag-a")
	wantJob("eag-a")
	if ref := reference(); ref == nil || ref.BootID != r.BootID() {
		t.Fatalf("reference boot = %+v, want %q", ref, r.BootID())
	}

	// Ordinary progress reports may omit the optional PlaySessionId; the
	// reference must survive them instead of flickering off.
	report(observe.PlaybackProgress, "")
	wantJob("eag-a")
	report(observe.PlaybackProgress, "eag-a")
	wantJob("eag-a")

	// A different conversion id replaces the reference.
	report(observe.PlaybackProgress, "eag-b")
	wantJob("eag-b")

	// A stop ends the whole playback, reference included.
	report(observe.PlaybackStopped, "eag-b")
	wantNone()

	// A new playing report without a conversion id is a fresh,
	// non-converted session: no stale reference may survive into it.
	report(observe.PlaybackPlaying, "eag-c")
	wantJob("eag-c")
	report(observe.PlaybackPlaying, "")
	wantNone()

	// Stopped without an id still ends the playback.
	report(observe.PlaybackPlaying, "eag-d")
	report(observe.PlaybackStopped, "")
	wantNone()
}
