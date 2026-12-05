package telemetry

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
)

// handle used to sweep every session and playback on each observe event. The
// sweep is now amortised to one per second bucket, but per-key lifecycle, the
// active gauge and the stopped-playback handoff must stay exact at the TTL
// boundary, as if every event swept.
func TestHandleAmortizesExpiryWithoutLosingBoundarySemantics(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time {
		now := base.Add(d)
		r.now = func() time.Time { return now }
		return now
	}
	r.handle(observe.Event{Kind: observe.KindPlayback, At: at(0), SessionID: "s", ItemID: "i", PlaybackEvent: observe.PlaybackPlaying})
	if got := r.sweeps.Load(); got != 1 {
		t.Fatalf("first event sweeps=%d want 1", got)
	}
	r.handle(observe.Event{Kind: observe.KindRequest, At: at(200 * time.Millisecond), SessionID: "s", Outcome: observe.OutcomeOK})
	if got := r.sweeps.Load(); got != 1 {
		t.Fatalf("event inside the bucket swept %d times", got)
	}
	// A stop just past the TTL, inside the bucket, must find the row retired:
	// no handoff, and no peak from a row that is no longer active.
	stopAt := at(playbackTTL + 100*time.Millisecond)
	r.handle(observe.Event{Kind: observe.KindPlayback, At: stopAt, SessionID: "s", ItemID: "i", PlaybackEvent: observe.PlaybackStopped})
	if queued := len(r.DrainStoppedPlaybacks(10)); queued != 0 {
		t.Fatalf("stopped-playback handoff queued = %d, want 0 for an expired row", queued)
	}
	if peak := r.sec.sum(stopAt, 1).PlaybacksMax; peak != 0 {
		t.Fatalf("PlaybacksMax = %d, want 0", peak)
	}
	// A later bucket sweeps again, and the row stays gone.
	before := r.sweeps.Load()
	r.handle(observe.Event{Kind: observe.KindRequest, At: at(playbackTTL + 2*time.Second), Outcome: observe.OutcomeOK})
	if r.sweeps.Load() != before+1 || len(r.playbacks) != 0 || len(r.ActivePlaybacks()) != 0 {
		t.Fatalf("sweeps=%d->%d playbacks=%d active=%d", before, r.sweeps.Load(), len(r.playbacks), len(r.ActivePlaybacks()))
	}
}

// Concurrent cold and stale callers must share one heap refresh instead of each
// running ReadMemStats, and the gauge must stay populated.
func TestHeapSampleSerializesConcurrentRefresh(t *testing.T) {
	for _, stale := range []bool{false, true} {
		r := New(nil)
		base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
		var calls atomic.Int32
		r.heapSample = func() uint64 { calls.Add(1); return 8192 }
		r.now = func() time.Time { return base }
		if stale {
			r.heapSampledAt = base.Add(-time.Hour)
		}
		start, wg := make(chan struct{}), sync.WaitGroup{}
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if got := r.heapBytes(base); got != 8192 {
					t.Errorf("heap=%d want 8192", got)
				}
			}()
		}
		close(start)
		wg.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("stale=%v samples=%d want 1 shared refresh", stale, got)
		}
		if got := r.LiveSnapshot().Runtime.HeapBytes; got != 8192 {
			t.Fatalf("gauge heap_bytes=%d want 8192", got)
		}
	}
}
