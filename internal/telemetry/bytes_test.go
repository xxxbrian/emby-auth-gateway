package telemetry

import (
	"io"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
)

func TestByteMeterLiveTotalsBeforeEnd(t *testing.T) {
	m := NewByteMeter()
	h := m.BeginTransfer(TransferMeta{SessionID: "s1", MediaMode: "direct", Method: "GET"})
	if h == nil || h.ID() == 0 {
		t.Fatal("expected non-zero transfer handle")
	}
	h.AddEgress(1_000_000)
	h.AddIngress(1_000_000)
	in, out := m.Totals()
	if in != 1_000_000 || out != 1_000_000 {
		t.Fatalf("totals in=%d out=%d", in, out)
	}
	active := m.ActiveTransfers()
	if len(active) != 1 || active[0].BytesOut != 1_000_000 {
		t.Fatalf("active=%+v", active)
	}
	if m.ActiveTransferCount() != 1 {
		t.Fatal("expected active transfer")
	}
	// LastSeen should advance with I/O.
	if !active[0].LastSeen.After(active[0].StartedAt) && !active[0].LastSeen.Equal(active[0].StartedAt) {
		// Allow equal if clock resolution is coarse; require non-zero.
		if active[0].LastSeen.IsZero() {
			t.Fatal("expected LastSeen set")
		}
	}
	h.End(nil)
	if in, out := h.Bytes(); in != 1_000_000 || out != 1_000_000 {
		t.Fatalf("retained bytes in=%d out=%d", in, out)
	}
	if m.ActiveTransferCount() != 0 {
		t.Fatal("expected no active transfers")
	}
	// End is idempotent: a second call keeps the retained handle bytes.
	h.End(nil)
	if in, out := h.Bytes(); in != 1_000_000 || out != 1_000_000 {
		t.Fatalf("double end retained bytes in=%d out=%d", in, out)
	}
}

func TestLiveBytesDriveSnapshotMbpsWithoutPhaseEnd(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return base }

	// Simulate sampler delta from live meter (stream still open).
	r.mu.Lock()
	r.sec.add(base, func(c *counters) { c.BytesOut += 2_500_000 })
	r.mu.Unlock()

	snap := r.LiveSnapshot()
	// 2.5e6 bytes * 8 / 1e6 / 10s = 2 Mbps
	if snap.Traffic.MbpsOut < 1.9 || snap.Traffic.MbpsOut > 2.1 {
		t.Fatalf("MbpsOut=%v want ~2", snap.Traffic.MbpsOut)
	}

	// A finished request must not add bytes to rings (bytes come only
	// from the live meter sample).
	r.handle(observe.Event{Kind: observe.KindRequest, At: base, StatusClass: observe.Status2xx, Outcome: observe.OutcomeOK})
	snap2 := r.LiveSnapshot()
	if snap2.Traffic.MbpsOut != snap.Traffic.MbpsOut {
		t.Fatalf("request event changed bandwidth: before=%v after=%v", snap.Traffic.MbpsOut, snap2.Traffic.MbpsOut)
	}
}

func TestSampleLiveBytesOnceWhileTransferOpen(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return base }

	h := r.Meter().BeginTransfer(TransferMeta{SessionID: "live", MediaMode: "direct", Method: "GET"})
	h.AddEgress(2_500_000)
	h.AddIngress(1_000_000)

	var prevIn, prevOut uint64
	r.SampleLiveBytesOnce(base, &prevIn, &prevOut)

	// Stream still open after sample.
	if r.Meter().ActiveTransferCount() != 1 {
		t.Fatal("transfer should remain open")
	}
	snap := r.LiveSnapshot()
	if snap.Traffic.MbpsOut < 1.9 || snap.Traffic.MbpsOut > 2.1 {
		t.Fatalf("MbpsOut=%v want ~2 while stream open", snap.Traffic.MbpsOut)
	}
	if snap.Traffic.MbpsIn < 0.7 || snap.Traffic.MbpsIn > 0.9 {
		t.Fatalf("MbpsIn=%v want ~0.8", snap.Traffic.MbpsIn)
	}

	// Second sample with no new bytes is a no-op.
	r.SampleLiveBytesOnce(base.Add(time.Second), &prevIn, &prevOut)
	snap2 := r.LiveSnapshot()
	if snap2.Traffic.MbpsOut != snap.Traffic.MbpsOut {
		t.Fatalf("idle sample changed MbpsOut: %v -> %v", snap.Traffic.MbpsOut, snap2.Traffic.MbpsOut)
	}

	// A body failure ends the transfer but samples no error: request outcomes
	// come from the final KindRequest event, not the meter.
	h.End(io.ErrUnexpectedEOF)
	r.SampleLiveBytesOnce(base.Add(2*time.Second), &prevIn, &prevOut)
	if c := r.sec.sum(base.Add(2*time.Second), rpsWindowSec); c.Errors != 0 {
		t.Fatalf("body failure sampled as request error: %+v", c)
	}
	if r.Meter().ActiveTransferCount() != 0 {
		t.Fatalf("transfer still open after failed end: %d", r.Meter().ActiveTransferCount())
	}
}

// TestRetainedMeterAndOutcomeCountersAfterAPIRemoval pins what P41 kept when it
// dropped the unused completion and body-error totals: cumulative forwarded
// bytes still come from the meter, a failed End still retires the transfer, and
// request outcomes still come from one KindRequest event.
func TestRetainedMeterAndOutcomeCountersAfterAPIRemoval(t *testing.T) {
	r := New(nil)
	base := time.Date(2026, 7, 21, 9, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return base }

	handle := r.Meter().BeginTransfer(TransferMeta{SessionID: "s1", ItemID: "i1", MediaMode: observe.MediaDirect})
	handle.AddEgress(3_000_000)
	handle.AddIngress(1_000_000)
	if in, out := r.Meter().Totals(); in != 1_000_000 || out != 3_000_000 {
		t.Fatalf("forwarded totals in=%d out=%d", in, out)
	}
	var prevIn, prevOut uint64
	r.SampleLiveBytesOnce(base, &prevIn, &prevOut)
	handle.End(io.ErrUnexpectedEOF)
	if in, out := handle.Bytes(); in != 1_000_000 || out != 3_000_000 {
		t.Fatalf("retained handle bytes in=%d out=%d", in, out)
	}
	// Ending must not move the cumulative counters backwards.
	if in, out := r.Meter().Totals(); in != 1_000_000 || out != 3_000_000 {
		t.Fatalf("totals after end in=%d out=%d", in, out)
	}
	if r.Meter().ActiveTransferCount() != 0 {
		t.Fatalf("transfers still open: %d", r.Meter().ActiveTransferCount())
	}
	// The meter records forwarded bytes only; body failures reach history as
	// request outcomes, never as a meter error total.
	if _, ok := any(r.Meter()).(interface{ ErrorTotal() uint64 }); ok {
		t.Fatal("meter still exposes a write-only error total")
	}

	r.handle(observe.Event{Kind: observe.KindRequest, At: base, StatusClass: observe.Status2xx, Outcome: observe.OutcomeOK})
	r.handle(observe.Event{Kind: observe.KindRequest, At: base, StatusClass: observe.Status5xx, Outcome: observe.OutcomeError})
	r.handle(observe.Event{Kind: observe.KindRequest, At: base, StatusClass: observe.Status0, Outcome: observe.OutcomeCanceled})
	r.handle(observe.Event{Kind: observe.KindUpstreamRequest, At: base, StatusClass: observe.Status2xx, Outcome: observe.OutcomeOK, DurationMS: 5})
	counters := r.sec.sum(base, rpsWindowSec)
	if counters.Requests != 3 || counters.Errors != 1 {
		t.Fatalf("request outcomes = %d requests / %d errors, want 3/1", counters.Requests, counters.Errors)
	}
	if counters.UpstreamRequests != 1 || counters.BytesOut != 3_000_000 {
		t.Fatalf("retained counters = %+v", counters)
	}
}
