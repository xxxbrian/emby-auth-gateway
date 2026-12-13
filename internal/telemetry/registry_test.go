package telemetry

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
)

func TestPlaybackTTLAndStopped(t *testing.T) {
	em := observe.NewEmitter(64)
	defer em.Close()
	r := New(em)

	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return base }

	r.handle(observe.Event{
		Kind:          observe.KindPlayback,
		At:            base,
		SessionID:     "sess-1",
		UserID:        "u1",
		Username:      "alice",
		ItemID:        "item-1",
		ItemName:      "Secret Movie",
		PlaybackEvent: observe.PlaybackPlaying,
		PositionTicks: 1_000_000,
	})
	if got := len(r.ActivePlaybacks()); got != 1 {
		t.Fatalf("active playbacks: got %d want 1", got)
	}

	// Within TTL
	r.now = func() time.Time { return base.Add(60 * time.Second) }
	if got := len(r.ActivePlaybacks()); got != 1 {
		t.Fatalf("within TTL: got %d", got)
	}

	// Past 90s TTL
	r.now = func() time.Time { return base.Add(91 * time.Second) }
	if got := len(r.ActivePlaybacks()); got != 0 {
		t.Fatalf("expired: got %d want 0", got)
	}

	// Stopped removes immediately
	r.now = func() time.Time { return base.Add(2 * time.Minute) }
	r.handle(observe.Event{
		Kind:          observe.KindPlayback,
		At:            base.Add(2 * time.Minute),
		SessionID:     "sess-1",
		ItemID:        "item-2",
		PlaybackEvent: observe.PlaybackProgress,
	})
	if got := len(r.ActivePlaybacks()); got != 1 {
		t.Fatalf("progress: got %d", got)
	}
	r.handle(observe.Event{
		Kind:          observe.KindPlayback,
		At:            base.Add(2 * time.Minute),
		SessionID:     "sess-1",
		ItemID:        "item-2",
		PlaybackEvent: observe.PlaybackStopped,
	})
	if got := len(r.ActivePlaybacks()); got != 0 {
		t.Fatalf("stopped: got %d want 0", got)
	}
}

func TestSessionTTL(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return base }

	r.handle(observe.Event{Kind: observe.KindSession, At: base, SessionID: "s1", UserID: "u1", Username: "alice", Device: "iPhone"})
	if r.ActiveSessionCount() != 1 {
		t.Fatalf("active sessions: %d", r.ActiveSessionCount())
	}

	r.now = func() time.Time { return base.Add(4 * time.Minute) }
	if r.ActiveSessionCount() != 1 {
		t.Fatal("should still be active at 4m")
	}

	r.now = func() time.Time { return base.Add(5*time.Minute + time.Second) }
	if r.ActiveSessionCount() != 0 {
		t.Fatalf("should expire after 5m, got %d", r.ActiveSessionCount())
	}
}

func TestExpiryQueuesTrackOnlyActiveRecords(t *testing.T) {
	r := New(nil)
	ev := observe.Event{Kind: observe.KindPlayback, PlaybackEvent: observe.PlaybackProgress, SessionID: "one"}
	base := time.Unix(1_800_000_000, 0)
	for i := range 1000 {
		ev.At = base.Add(time.Duration(i) * time.Millisecond)
		ev.ItemID = []string{"a", "b", "c"}[i%3]
		r.handle(ev)
	}
	if len(r.sessionExpiry) != 1 || len(r.playbackExpiry) != 3 {
		t.Fatalf("after renewals: %d sessions and %d playbacks queued", len(r.sessionExpiry), len(r.playbackExpiry))
	}
	ev.PlaybackEvent = observe.PlaybackStopped
	r.handle(ev)
	ev.ItemID = "b"
	ev.Outcome = observe.OutcomeDenied
	r.handle(ev)
	ev.ItemID = "c"
	if len(r.playbackExpiry) != 1 || r.playbackExpiry[0].key != playbackKey(ev) {
		t.Fatal("stopped or denied playback retained in expiry queue")
	}
	r.now = func() time.Time { return base.Add(sessionTTL + time.Second) }
	if r.ActiveSessionCount() != 0 || len(r.sessionExpiry) != 0 || len(r.playbackExpiry) != 0 {
		t.Fatal("expired records retained in queues")
	}
}

func TestMediaTransferOpenAndComplete(t *testing.T) {
	r := New(nil)
	// Active transfers are meter-backed (unique handles), not event-derived keys.
	h := r.Meter().BeginTransfer(TransferMeta{SessionID: "s1", ItemID: "i1", MediaMode: observe.MediaDirect})
	if got := len(r.ActiveTransfers()); got != 1 {
		t.Fatalf("open transfers: %d", got)
	}
	if r.ActiveTransferCount() != 1 {
		t.Fatal("expected the open transfer to count")
	}
	h.AddEgress(5000)
	h.End(nil)
	if got := len(r.ActiveTransfers()); got != 0 {
		t.Fatalf("completed transfers: %d", got)
	}
}

func TestMediaTransferPhaseStartEnd(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return base }

	h := r.Meter().BeginTransfer(TransferMeta{SessionID: "s1", ItemID: "i1", MediaMode: observe.MediaDirect, Method: "GET"})
	if got := len(r.ActiveTransfers()); got != 1 {
		t.Fatalf("active during transfer: got %d want 1", got)
	}
	h.AddEgress(9000)
	// Live bytes visible before end.
	if _, out := r.Meter().Totals(); out != 9000 {
		t.Fatalf("live egress=%d", out)
	}

	// Transfers never count as requests; bandwidth comes from the sampler.
	snap := r.LiveSnapshot()
	if snap.Traffic.RPS != 0 || snap.Traffic.MbpsOut != 0 {
		t.Fatalf("transfer must not affect RPS/Mbps before sampling: rps=%v mbps=%v", snap.Traffic.RPS, snap.Traffic.MbpsOut)
	}
	h.End(nil)
	if r.ActiveTransferCount() != 0 {
		t.Fatal("expected no open transfer after end")
	}
}

func TestTransferEndHandsOffFinalBytes(t *testing.T) {
	r := New(nil)
	live := r.Meter().BeginTransfer(TransferMeta{SessionID: "s1", UserID: "u1", ItemID: "i1"})
	short := r.Meter().BeginTransfer(TransferMeta{SessionID: "s1", UserID: "u1", ItemID: "i1"})
	noItem := r.Meter().BeginTransfer(TransferMeta{SessionID: "s1"})
	live.AddEgress(100)
	short.AddEgress(40)
	short.End(nil)
	noItem.AddEgress(7)
	noItem.End(nil)

	active := r.ActiveTransfers()
	if len(active) != 1 || active[0].ID != live.ID() || active[0].BytesOut != 100 {
		t.Fatalf("active = %+v", active)
	}
	ended := r.DrainEndedTransfers(0)
	if len(ended) != 1 || ended[0].ID != short.ID() || ended[0].BytesOut != 40 || ended[0].ItemID != "i1" || ended[0].UserID != "u1" {
		t.Fatalf("ended = %+v (transfers without an item are not handed off)", ended)
	}
	live.AddEgress(25)
	live.End(nil)
	live.End(nil) // idempotent: one record
	ended = r.DrainEndedTransfers(0)
	if len(ended) != 1 || ended[0].BytesOut != 125 {
		t.Fatalf("final bytes = %+v", ended)
	}
	if more := r.DrainEndedTransfers(0); len(more) != 0 {
		t.Fatalf("drained twice: %+v", more)
	}
}

func TestTransferEndHandoffIsBounded(t *testing.T) {
	m := NewByteMeter()
	for i := 0; i < endedTransferCapacity+3; i++ {
		m.BeginTransfer(TransferMeta{ItemID: "i"}).End(nil)
	}
	if got := len(m.DrainEnded(0)); got != endedTransferCapacity {
		t.Fatalf("kept %d want %d", got, endedTransferCapacity)
	}
	if m.EndedDrops() != 3 {
		t.Fatalf("drops = %d", m.EndedDrops())
	}
}

func TestStoppedPlaybackHandsOffFinalReport(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return base }
	r.handle(observe.Event{Kind: observe.KindPlayback, At: base, SessionID: "s1", UserID: "u1", ItemID: "i1", PlaybackEvent: observe.PlaybackPlaying, PositionTicks: 10})
	r.handle(observe.Event{Kind: observe.KindPlayback, At: base.Add(3 * time.Second), SessionID: "s1", UserID: "u1", ItemID: "i1", PlaybackEvent: observe.PlaybackStopped, PositionTicks: 30_000_000})
	if n := len(r.ActivePlaybacks()); n != 0 {
		t.Fatalf("active = %d", n)
	}
	stopped := r.DrainStoppedPlaybacks(0)
	if len(stopped) != 1 {
		t.Fatalf("stopped = %+v", stopped)
	}
	p := stopped[0]
	if p.ItemID != "i1" || p.PositionTicks != 30_000_000 || !p.StartedAt.Equal(base) || !p.LastSeen.Equal(base.Add(3*time.Second)) {
		t.Fatalf("final = %+v", p)
	}
	// A stop for a playback that was never reported has nothing to hand off.
	r.handle(observe.Event{Kind: observe.KindPlayback, At: base, SessionID: "s2", ItemID: "i2", PlaybackEvent: observe.PlaybackStopped})
	if more := r.DrainStoppedPlaybacks(0); len(more) != 0 {
		t.Fatalf("unexpected = %+v", more)
	}
}

func TestMediaTransferUniqueHandlesWithoutItemID(t *testing.T) {
	r := New(nil)
	// Concurrent HLS segments get unique handles (no session+mode collapse).
	h1 := r.Meter().BeginTransfer(TransferMeta{SessionID: "sess-a", MediaMode: observe.MediaHLS, Method: "GET"})
	h2 := r.Meter().BeginTransfer(TransferMeta{SessionID: "sess-a", MediaMode: observe.MediaHLS, Method: "GET"})
	if h1.ID() == h2.ID() {
		t.Fatal("expected unique transfer ids")
	}
	if got := len(r.ActiveTransfers()); got != 2 {
		t.Fatalf("open concurrent: %d", got)
	}
	h1.End(nil)
	if got := len(r.ActiveTransfers()); got != 1 {
		t.Fatalf("after one end: %d", got)
	}
	h2.End(nil)
	if got := len(r.ActiveTransfers()); got != 0 {
		t.Fatalf("after both end: %d", got)
	}
}

func TestRequestRefreshesSessionLastSeen(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return base }

	r.handle(observe.Event{
		Kind:      observe.KindAuthLogin,
		At:        base,
		SessionID: "s1",
		UserID:    "u1",
		Username:  "alice",
		Outcome:   observe.OutcomeOK,
	})
	if r.ActiveSessionCount() != 1 {
		t.Fatal("expected session after login")
	}

	// Near expiry without refresh would drop; KindRequest should keep it alive.
	nearExpiry := base.Add(4*time.Minute + 50*time.Second)
	r.now = func() time.Time { return nearExpiry }
	r.handle(observe.Event{
		Kind:      observe.KindRequest,
		At:        nearExpiry,
		SessionID: "s1",
		UserID:    "u1",
		Username:  "alice",
		Outcome:   observe.OutcomeOK,
	})

	// 4m50s after the request refresh — still within 5m TTL from last_seen.
	r.now = func() time.Time { return nearExpiry.Add(4*time.Minute + 50*time.Second) }
	if r.ActiveSessionCount() != 1 {
		t.Fatal("KindRequest should refresh session last_seen")
	}

	// Past TTL from last request.
	r.now = func() time.Time { return nearExpiry.Add(5*time.Minute + time.Second) }
	if r.ActiveSessionCount() != 0 {
		t.Fatalf("should expire after 5m without further activity, got %d", r.ActiveSessionCount())
	}
}

func TestDropCounterInSnapshot(t *testing.T) {
	em := observe.NewEmitter(1)
	defer em.Close()
	r := New(em)

	// Fill buffer without consumer
	if !em.TryEmit(observe.Event{Kind: observe.KindRequest}) {
		t.Fatal("first emit")
	}
	if em.TryEmit(observe.Event{Kind: observe.KindRequest}) {
		t.Fatal("expected drop")
	}
	if em.Drops() != 1 {
		t.Fatalf("drops: %d", em.Drops())
	}

	snap := r.LiveSnapshot()
	if snap.Reliability.TelemetryDrops != 1 {
		t.Fatalf("snapshot drops: %d", snap.Reliability.TelemetryDrops)
	}
	if snap.BootID == "" {
		t.Fatal("expected boot_id")
	}
}

// addSampledBytes stands in for the live byte sampler.
func addSampledBytes(r *Registry, at time.Time, in, out int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn := func(c *counters) { c.BytesIn += in; c.BytesOut += out }
	r.sec.add(at, fn)
	r.min.add(at, fn)
}

func TestRateCalculations(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	// Process 20 requests over 10 seconds with known bytes and some errors.
	for i := 0; i < 20; i++ {
		at := base.Add(time.Duration(i) * time.Second)
		r.now = func() time.Time { return at }
		outcome := observe.OutcomeOK
		status := observe.Status2xx
		if i%5 == 0 {
			outcome = observe.OutcomeError
			status = observe.Status5xx
		}
		r.handle(observe.Event{
			Kind:        observe.KindRequest,
			At:          at,
			Outcome:     outcome,
			StatusClass: status,
		})
		addSampledBytes(r, at, 1_000_000, 2_000_000)
	}
	// Snapshot at last second of the window
	last := base.Add(19 * time.Second)
	r.now = func() time.Time { return last }
	snap := r.LiveSnapshot()

	// rps over last 10s: requests at t=10..19 = 10 requests → 1.0 rps
	if snap.Traffic.RPS < 0.9 || snap.Traffic.RPS > 1.1 {
		t.Fatalf("rps: got %v want ~1.0", snap.Traffic.RPS)
	}
	// mbps_out: 10 * 2MB * 8 / 10s / 1e6 = 16 Mbps
	if snap.Traffic.MbpsOut < 15 || snap.Traffic.MbpsOut > 17 {
		t.Fatalf("mbps_out: got %v want ~16", snap.Traffic.MbpsOut)
	}
	// error rate 15m: 4 errors / 20 requests = 0.2
	if snap.Traffic.ErrorRate15m < 0.15 || snap.Traffic.ErrorRate15m > 0.25 {
		t.Fatalf("error_rate_15m: got %v want ~0.2", snap.Traffic.ErrorRate15m)
	}

	// Capacity rejects
	r.handle(observe.Event{Kind: observe.KindCapacityReject, At: last, Outcome: observe.OutcomeDenied})
	r.handle(observe.Event{Kind: observe.KindCapacityReject, At: last, Outcome: observe.OutcomeDenied})
	snap = r.LiveSnapshot()
	if snap.Capacity.Rejects5m != 2 {
		t.Fatalf("rejects_5m: %d", snap.Capacity.Rejects5m)
	}
	// The rejected requests are counted by their own KindRequest events.
	if got := r.min.sum(last, errorWindowMin); got.Requests != 20 || got.Errors != 4 {
		t.Fatalf("rejects changed request counts: %+v", got)
	}
}

func TestUpstreamAndReliability(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return base }

	r.handle(observe.Event{
		Kind:        observe.KindUpstreamRequest,
		At:          base,
		Outcome:     observe.OutcomeOK,
		StatusClass: observe.Status2xx,
		DurationMS:  42,
	})
	r.handle(observe.Event{
		Kind:        observe.KindUpstreamAuthRefresh,
		At:          base,
		Outcome:     observe.OutcomeOK,
		StatusClass: observe.Status2xx,
	})
	r.handle(observe.Event{
		Kind:      observe.KindReliability,
		At:        base,
		Outcome:   observe.OutcomeError,
		ErrorKind: observe.ReliabilityUserdataWrite,
	})
	r.handle(observe.Event{
		Kind:      observe.KindReliability,
		At:        base,
		Outcome:   observe.OutcomeError,
		ErrorKind: observe.ReliabilityOverlay,
	})
	r.handle(observe.Event{Kind: observe.KindReliability, At: base, ErrorKind: "unknown"})

	snap := r.LiveSnapshot()
	if snap.Upstream.LastLatencyMS != 42 {
		t.Fatalf("latency: %d", snap.Upstream.LastLatencyMS)
	}
	if snap.Upstream.AuthState != AuthStateHealthy {
		t.Fatalf("auth_state: %q want %q", snap.Upstream.AuthState, AuthStateHealthy)
	}
	if snap.Upstream.LastAuthAt == nil {
		t.Fatal("expected last_auth_at")
	}
	if snap.Upstream.LastAuthError != "" {
		t.Fatalf("last_auth_error: %q want empty", snap.Upstream.LastAuthError)
	}
	if snap.Upstream.LastOKAt == nil {
		t.Fatal("expected last_ok_at")
	}
	if snap.Reliability.UserdataWriteFail5m != 1 {
		t.Fatalf("userdata fails: %d", snap.Reliability.UserdataWriteFail5m)
	}
	if snap.Reliability.OverlayFail5m != 1 {
		t.Fatalf("overlay fails: %d", snap.Reliability.OverlayFail5m)
	}
	// Upstream attempts, auth refreshes and reliability events are not
	// client requests.
	if got := r.min.sum(base, errorWindowMin); got.Requests != 0 || got.Errors != 0 || got.UpstreamRequests != 1 {
		t.Fatalf("counters = %+v", got)
	}
}

func TestAuthStateThreeStateTransitions(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return base }

	// Startup: unknown, always serialized.
	snap := r.LiveSnapshot()
	if snap.Upstream.AuthState != AuthStateUnknown {
		t.Fatalf("initial auth_state: %q want %q", snap.Upstream.AuthState, AuthStateUnknown)
	}
	if snap.Upstream.LastAuthAt != nil || snap.Upstream.LastAuthError != "" {
		t.Fatalf("initial auth fields: at=%v err=%q", snap.Upstream.LastAuthAt, snap.Upstream.LastAuthError)
	}

	// 2xx managed upstream request -> healthy + timestamp, clears error.
	r.handle(observe.Event{
		Kind:        observe.KindUpstreamRequest,
		At:          base,
		Outcome:     observe.OutcomeOK,
		StatusClass: observe.Status2xx,
		DurationMS:  10,
	})
	snap = r.LiveSnapshot()
	if snap.Upstream.AuthState != AuthStateHealthy {
		t.Fatalf("after 2xx: auth_state=%q", snap.Upstream.AuthState)
	}
	if snap.Upstream.LastAuthAt == nil || !snap.Upstream.LastAuthAt.Equal(base) {
		t.Fatalf("after 2xx: last_auth_at=%v want %v", snap.Upstream.LastAuthAt, base)
	}
	if snap.Upstream.LastAuthError != "" {
		t.Fatalf("after 2xx: last_auth_error=%q", snap.Upstream.LastAuthError)
	}

	// 4xx / 5xx / network (status0) must not change auth state.
	prevAuthAt := *snap.Upstream.LastAuthAt
	for i, class := range []string{observe.Status4xx, observe.Status5xx, observe.Status0} {
		at := base.Add(time.Duration(i+1) * time.Second)
		outcome := observe.OutcomeOK
		if class != observe.Status4xx {
			outcome = observe.OutcomeError
		}
		r.handle(observe.Event{
			Kind:        observe.KindUpstreamRequest,
			At:          at,
			Outcome:     outcome,
			StatusClass: class,
		})
		snap = r.LiveSnapshot()
		if snap.Upstream.AuthState != AuthStateHealthy {
			t.Fatalf("after %s: auth_state=%q want healthy", class, snap.Upstream.AuthState)
		}
		if snap.Upstream.LastAuthAt == nil || !snap.Upstream.LastAuthAt.Equal(prevAuthAt) {
			t.Fatalf("after %s: last_auth_at changed to %v", class, snap.Upstream.LastAuthAt)
		}
		if snap.Upstream.LastAuthError != "" {
			t.Fatalf("after %s: last_auth_error=%q", class, snap.Upstream.LastAuthError)
		}
	}

	// Explicit refresh failure -> failing with stable code.
	failAt := base.Add(10 * time.Second)
	r.handle(observe.Event{
		Kind:      observe.KindUpstreamAuthRefresh,
		At:        failAt,
		Outcome:   observe.OutcomeError,
		ErrorKind: observe.AuthErrorRefreshFailed,
	})
	snap = r.LiveSnapshot()
	if snap.Upstream.AuthState != AuthStateFailing {
		t.Fatalf("after refresh fail: auth_state=%q", snap.Upstream.AuthState)
	}
	if snap.Upstream.LastAuthError != observe.AuthErrorRefreshFailed {
		t.Fatalf("after refresh fail: last_auth_error=%q", snap.Upstream.LastAuthError)
	}
	// last_auth_at remains last successful auth evidence.
	if snap.Upstream.LastAuthAt == nil || !snap.Upstream.LastAuthAt.Equal(prevAuthAt) {
		t.Fatalf("after refresh fail: last_auth_at=%v want %v", snap.Upstream.LastAuthAt, prevAuthAt)
	}

	// auth_unavailable is also a stable failing code.
	r.handle(observe.Event{
		Kind:      observe.KindUpstreamAuthRefresh,
		At:        failAt.Add(time.Second),
		Outcome:   observe.OutcomeError,
		ErrorKind: observe.AuthErrorAuthUnavailable,
	})
	snap = r.LiveSnapshot()
	if snap.Upstream.AuthState != AuthStateFailing || snap.Upstream.LastAuthError != observe.AuthErrorAuthUnavailable {
		t.Fatalf("auth_unavailable: state=%q err=%q", snap.Upstream.AuthState, snap.Upstream.LastAuthError)
	}

	// Non-stable ErrorKind is bounded to refresh_failed.
	r.handle(observe.Event{
		Kind:      observe.KindUpstreamAuthRefresh,
		At:        failAt.Add(2 * time.Second),
		Outcome:   observe.OutcomeError,
		ErrorKind: "connection reset by peer and a very long raw string",
	})
	snap = r.LiveSnapshot()
	if snap.Upstream.LastAuthError != observe.AuthErrorRefreshFailed {
		t.Fatalf("raw error kind: last_auth_error=%q want %q", snap.Upstream.LastAuthError, observe.AuthErrorRefreshFailed)
	}

	// Recovery via successful refresh: healthy, clears error, updates timestamp.
	okAt := base.Add(20 * time.Second)
	r.handle(observe.Event{
		Kind:        observe.KindUpstreamAuthRefresh,
		At:          okAt,
		Outcome:     observe.OutcomeOK,
		StatusClass: observe.Status2xx,
	})
	snap = r.LiveSnapshot()
	if snap.Upstream.AuthState != AuthStateHealthy {
		t.Fatalf("after refresh ok: auth_state=%q", snap.Upstream.AuthState)
	}
	if snap.Upstream.LastAuthError != "" {
		t.Fatalf("after refresh ok: last_auth_error=%q", snap.Upstream.LastAuthError)
	}
	if snap.Upstream.LastAuthAt == nil || !snap.Upstream.LastAuthAt.Equal(okAt) {
		t.Fatalf("after refresh ok: last_auth_at=%v want %v", snap.Upstream.LastAuthAt, okAt)
	}

	// Fail again then recover via managed 2xx request.
	r.handle(observe.Event{
		Kind:      observe.KindUpstreamAuthRefresh,
		At:        okAt.Add(time.Second),
		Outcome:   observe.OutcomeError,
		ErrorKind: observe.AuthErrorRefreshFailed,
	})
	recoverAt := okAt.Add(2 * time.Second)
	r.handle(observe.Event{
		Kind:        observe.KindUpstreamRequest,
		At:          recoverAt,
		Outcome:     observe.OutcomeOK,
		StatusClass: observe.Status2xx,
	})
	snap = r.LiveSnapshot()
	if snap.Upstream.AuthState != AuthStateHealthy || snap.Upstream.LastAuthError != "" {
		t.Fatalf("2xx recovery: state=%q err=%q", snap.Upstream.AuthState, snap.Upstream.LastAuthError)
	}
	if snap.Upstream.LastAuthAt == nil || !snap.Upstream.LastAuthAt.Equal(recoverAt) {
		t.Fatalf("2xx recovery: last_auth_at=%v want %v", snap.Upstream.LastAuthAt, recoverAt)
	}
}

func TestSnapshotRaceSafe(t *testing.T) {
	em := observe.NewEmitter(256)
	defer em.Close()
	r := New(em)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.Start(ctx)
	}()

	// producers
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				em.TryEmit(observe.Event{
					Kind:          observe.KindPlayback,
					SessionID:     "s",
					ItemID:        "i",
					PlaybackEvent: observe.PlaybackProgress,
					PositionTicks: int64(j),
				})
				em.TryEmit(observe.Event{
					Kind:        observe.KindRequest,
					Outcome:     observe.OutcomeOK,
					StatusClass: observe.Status2xx,
				})
				_ = r.LiveSnapshot()
				_ = r.ActivePlaybacks()
				_ = r.ActiveTransfers()
				_ = r.ActiveSessionCount()
				_ = r.ActiveTransferCount()
			}
		}(i)
	}

	time.Sleep(50 * time.Millisecond)
	cancel()
	// Close emitter to unblock Start if still reading
	em.Close()
	wg.Wait()
}

func TestStartConsumesEvents(t *testing.T) {
	em := observe.NewEmitter(16)
	r := New(em)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		r.Start(ctx)
		close(done)
	}()

	if !em.TryEmit(observe.Event{
		Kind:          observe.KindPlayback,
		SessionID:     "s1",
		ItemID:        "i1",
		PlaybackEvent: observe.PlaybackPlaying,
	}) {
		t.Fatal("emit")
	}

	// wait for consumption
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(r.ActivePlaybacks()) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(r.ActivePlaybacks()) != 1 {
		t.Fatal("event not consumed")
	}

	cancel()
	em.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not exit")
	}
}

func TestRequestCountsFinalStatus(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return base }
	for _, ev := range []observe.Event{
		{StatusClass: observe.Status2xx, Outcome: observe.OutcomeOK},
		{StatusClass: observe.Status4xx, Outcome: observe.OutcomeOK}, // unauthenticated
		{StatusClass: observe.Status5xx, Outcome: observe.OutcomeError},
		{StatusClass: observe.Status0, Outcome: observe.OutcomeError},    // failed after commit
		{StatusClass: observe.Status0, Outcome: observe.OutcomeCanceled}, // client went away
		{StatusClass: observe.Status5xx},                                 // no outcome: status decides
	} {
		ev.Kind, ev.At = observe.KindRequest, base
		r.handle(ev)
	}
	// Liveness and login events never count as requests.
	r.handle(observe.Event{Kind: observe.KindSession, At: base, SessionID: "s1"})
	r.handle(observe.Event{Kind: observe.KindAuthLogin, At: base, SessionID: "s2", Outcome: observe.OutcomeOK})
	r.handle(observe.Event{Kind: observe.KindAuthLogin, At: base, Outcome: observe.OutcomeDenied})
	r.handle(observe.Event{Kind: observe.KindUpstreamAuthRefresh, At: base, Outcome: observe.OutcomeError, StatusClass: observe.Status5xx})
	got := r.min.sum(base, 1)
	if got.Requests != 6 || got.Errors != 3 {
		t.Fatalf("requests=%d errors=%d want 6/3", got.Requests, got.Errors)
	}
	if r.ActiveSessionCount() != 2 {
		t.Fatalf("sessions = %d", r.ActiveSessionCount())
	}
}
