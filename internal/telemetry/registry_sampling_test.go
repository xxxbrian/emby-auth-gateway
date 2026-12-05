package telemetry

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
)

// handle ran a full session/playback sweep on every observe event. The sweep
// must stay exact at the TTL boundaries without repeating inside the window.
func TestHandleThrottlesExpirySweep(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time { r.now = func() time.Time { return base.Add(d) }; return r.now() }
	r.handle(observe.Event{Kind: observe.KindPlayback, At: at(0), SessionID: "s", ItemID: "i", PlaybackEvent: observe.PlaybackPlaying})
	if got := r.sweeps.Load(); got != 1 {
		t.Fatalf("first event sweeps=%d want 1", got)
	}
	r.handle(observe.Event{Kind: observe.KindRequest, At: at(200 * time.Millisecond), SessionID: "s", Outcome: observe.OutcomeOK})
	if got := r.sweeps.Load(); got != 1 {
		t.Fatalf("event inside the window swept %d times", got)
	}
	// Past the window the sweep runs again, and expiry must not be delayed
	// past the playback TTL.
	r.handle(observe.Event{Kind: observe.KindRequest, At: at(playbackTTL + time.Second), Outcome: observe.OutcomeOK})
	if r.sweeps.Load() != 2 || len(r.playbacks) != 0 || len(r.ActivePlaybacks()) != 0 {
		t.Fatalf("sweeps=%d playbacks=%d active=%d", r.sweeps.Load(), len(r.playbacks), len(r.ActivePlaybacks()))
	}
}

// HeapBytes feeds the admin runtime gauge per /live frame. It must stay
// populated while reusing one reading across the interval.
func TestLiveSnapshotReusesHeapSample(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	r.heapSample = func() uint64 { calls.Add(1); return 4096 }
	r.now = func() time.Time { return base }
	// Two frames inside the interval reuse one sample; the gauge stays populated.
	if got := r.LiveSnapshot().Runtime.HeapBytes; got != 4096 || calls.Load() != 1 {
		t.Fatalf("first frame heap=%d calls=%d", got, calls.Load())
	}
	if got := r.heapBytes(); got != 4096 || calls.Load() != 1 {
		t.Fatalf("inside interval heap=%d calls=%d", got, calls.Load())
	}
	r.now = func() time.Time { return base.Add(2 * time.Second) }
	if got := r.heapBytes(); got != 4096 || calls.Load() != 2 {
		t.Fatalf("after interval sample=%d calls=%d", got, calls.Load())
	}
}
