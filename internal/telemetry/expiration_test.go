package telemetry

import (
	"fmt"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
)

func playbackEvent(at time.Time, event, sessionID, itemID string) observe.Event {
	return observe.Event{
		Kind:          observe.KindPlayback,
		At:            at,
		SessionID:     sessionID,
		ItemID:        itemID,
		PlaybackEvent: event,
	}
}

func requestEvent(at time.Time) observe.Event {
	return observe.Event{
		Kind:        observe.KindRequest,
		At:          at,
		Outcome:     observe.OutcomeOK,
		StatusClass: observe.Status2xx,
	}
}

func TestExpirationFollowsSessionRenewals(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	r := New(nil)
	now := base
	r.now = func() time.Time { return now }
	r.handle(observe.Event{Kind: observe.KindSession, At: base, SessionID: "one"})
	r.handle(observe.Event{Kind: observe.KindSession, At: base.Add(time.Second), SessionID: "two"})
	renewed := base.Add(sessionTTL)
	r.handle(observe.Event{Kind: observe.KindRequest, At: renewed, SessionID: "one"})
	now = renewed.Add(time.Second)
	if got := r.ActiveSessionCount(); got != 2 {
		t.Fatalf("at second session's deadline: got %d sessions, want 2", got)
	}
	now = now.Add(time.Nanosecond)
	if got := r.ActiveSessionCount(); got != 1 || r.sessions["one"] == nil {
		t.Fatal("only the renewed session should be active")
	}
	// Event timestamps also drive expiry before the next snapshot.
	r.handle(requestEvent(renewed.Add(sessionTTL + time.Nanosecond)))
	if got := r.ActiveSessionCount(); got != 0 {
		t.Fatalf("after renewed deadline: got %d sessions, want 0", got)
	}
}

func TestExpirationOutOfOrderPlayback(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	for _, renew := range []bool{false, true} {
		t.Run(fmt.Sprintf("renew=%t", renew), func(t *testing.T) {
			r := New(nil)
			now := base
			r.now = func() time.Time { return now }
			first := base.Add(80 * time.Second)
			late := base.Add(10 * time.Second)
			r.handle(playbackEvent(base.Add(30*time.Second), observe.PlaybackPlaying, "other", "item"))
			r.handle(playbackEvent(first, observe.PlaybackPlaying, "one", "item"))
			// This report moves the second playback ahead of the original heap root.
			r.handle(playbackEvent(late, observe.PlaybackProgress, "one", "item"))
			last := late
			if renew {
				last = base.Add(50 * time.Second)
				r.handle(playbackEvent(last, observe.PlaybackProgress, "one", "item"))
			}
			now = late.Add(playbackTTL)
			if len(r.ActivePlaybacks()) != 2 {
				t.Fatal("both playbacks should be active at the earlier deadline")
			}
			now = now.Add(time.Nanosecond)
			active := r.ActivePlaybacks()
			if !renew && (len(active) != 1 || active[0].SessionID != "other") {
				t.Fatalf("late report should expire first, got %+v", active)
			}
			now = base.Add(30*time.Second + playbackTTL + time.Nanosecond)
			active = r.ActivePlaybacks()
			if !renew {
				if len(active) != 0 {
					t.Fatalf("stale playbacks: %+v", active)
				}
				return
			}
			if len(active) != 1 || !active[0].StartedAt.Equal(first) || !active[0].LastSeen.Equal(last) {
				t.Fatalf("expected renewed playback with original start, got %+v", active)
			}
			now = last.Add(playbackTTL + time.Nanosecond)
			if len(r.ActivePlaybacks()) != 0 {
				t.Fatal("renewed playback survived its deadline")
			}
		})
	}
}

func TestExpirationPlaybackKeyReuse(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct {
		name        string
		elapsed     time.Duration
		stop        bool
		denied      bool
		wantHandoff bool
	}{
		{name: "expired", elapsed: playbackTTL + time.Nanosecond},
		{name: "stop at deadline", elapsed: playbackTTL, stop: true, wantHandoff: true},
		{name: "late stop", elapsed: playbackTTL + time.Nanosecond, stop: true},
		{name: "denied stop", elapsed: time.Second, stop: true, denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := New(nil)
			now := base.Add(tc.elapsed)
			r.now = func() time.Time { return now }
			r.handle(playbackEvent(base, observe.PlaybackPlaying, "one", "item"))
			if tc.stop {
				stop := playbackEvent(now, observe.PlaybackStopped, "one", "item")
				stop.PositionTicks = 42_000_000
				if tc.denied {
					stop.Outcome = observe.OutcomeDenied
				}
				r.handle(stop)
			}
			r.handle(playbackEvent(now, observe.PlaybackProgress, "one", "item"))
			active := r.ActivePlaybacks()
			if len(active) != 1 || !active[0].StartedAt.Equal(now) || !active[0].LastSeen.Equal(now) {
				t.Fatalf("expected a fresh playback, got %+v", active)
			}
			stopped := r.DrainStoppedPlaybacks(0)
			if tc.wantHandoff {
				if len(stopped) != 1 || !stopped[0].StartedAt.Equal(base) || !stopped[0].LastSeen.Equal(now) || stopped[0].PositionTicks != 42_000_000 {
					t.Fatalf("wrong final report: %+v", stopped)
				}
			} else if len(stopped) != 0 {
				t.Fatalf("unexpected final report: %+v", stopped)
			}
		})
	}
}

// Expiry runs before the per-event playback gauge sample, so records that are
// exactly TTL old still peak in their second, and expired records never leak
// into a later second's peak.
func TestExpirationSecondPeakBoundary(t *testing.T) {
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	r := New(nil)
	now := base
	r.now = func() time.Time { return now }

	for _, session := range []string{"s1", "s2", "s3"} {
		r.handle(playbackEvent(base, observe.PlaybackPlaying, session, "item"))
	}
	if c, ok := r.sec.at(base); !ok || c.PlaybacksMax != 3 {
		t.Fatalf("creation second peak = %d (ok=%v), want 3", c.PlaybacksMax, ok)
	}

	boundary := base.Add(playbackTTL)
	now = boundary
	if got := len(r.ActivePlaybacks()); got != 3 {
		t.Fatalf("at TTL: active playbacks = %d, want 3", got)
	}
	r.handle(requestEvent(boundary))
	if c, ok := r.sec.at(boundary); !ok || c.PlaybacksMax != 3 {
		t.Fatalf("boundary second peak = %d (ok=%v), want 3", c.PlaybacksMax, ok)
	}

	// Same second, one nanosecond past the deadline: all three expire before
	// the gauge sample, but the peak already recorded for that second stands.
	past := boundary.Add(time.Nanosecond)
	now = past
	r.handle(requestEvent(past))
	if got := len(r.ActivePlaybacks()); got != 0 {
		t.Fatalf("1ns past TTL: active playbacks = %d, want 0", got)
	}
	if c, ok := r.sec.at(boundary); !ok || c.PlaybacksMax != 3 {
		t.Fatalf("boundary second peak after expiry = %d (ok=%v), want 3", c.PlaybacksMax, ok)
	}

	// The next second samples an empty table, not the stale gauge.
	next := boundary.Add(time.Second)
	now = next
	r.handle(requestEvent(next))
	if c, ok := r.sec.at(next); !ok || c.PlaybacksMax != 0 {
		t.Fatalf("next second peak = %d (ok=%v), want 0", c.PlaybacksMax, ok)
	}
	if c, ok := r.min.at(boundary); !ok || c.PlaybacksMax != 3 {
		t.Fatalf("minute peak = %d (ok=%v), want 3", c.PlaybacksMax, ok)
	}
}

// BenchmarkExpirationRequestHotPath builds the playback table with real reports,
// then measures request handling while the clock advances and roughly one
// playback per 16 events ages past its 90s TTL.
func BenchmarkExpirationRequestHotPath(b *testing.B) {
	for _, n := range []int{512, 8192} {
		b.Run(fmt.Sprintf("active=%d", n), func(b *testing.B) {
			benchmarkExpirationRequestHotPath(b, n)
		})
	}
}

func benchmarkExpirationRequestHotPath(b *testing.B, n int) {
	const perExpiry = 16
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	step := playbackTTL / time.Duration(n)
	advance := step/time.Duration(perExpiry) + time.Nanosecond
	cycle := perExpiry * n // events until every seeded playback has expired

	r := New(nil)

	seed := func(start time.Time) {
		for i := 0; i < n; i++ {
			at := start.Add(time.Duration(i) * step)
			r.handle(playbackEvent(at, observe.PlaybackPlaying, fmt.Sprintf("s%d", i), "item"))
		}
	}

	start := base
	seed(start)
	at := start.Add(playbackTTL) // oldest entry is the first to expire

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if i > 0 && i%cycle == 0 {
			// The table drained; rebuild it outside the measurement.
			b.StopTimer()
			start = at.Add(playbackTTL)
			seed(start)
			at = start.Add(playbackTTL)
			b.StartTimer()
		}
		at = at.Add(advance)
		r.handle(requestEvent(at))
	}
}
