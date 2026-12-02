package telemetry

import (
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
)

func TestMinuteSampleProjectsClosedMinute(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	now := base.Add(10 * time.Second)
	r := New(nil)
	r.started = base.Add(-time.Hour)
	r.now = func() time.Time { return now }

	r.handle(observe.Event{Kind: observe.KindUpstreamRequest, At: base.Add(5 * time.Second), StatusClass: observe.Status2xx, DurationMS: 120, Outcome: observe.OutcomeOK})
	r.handle(observe.Event{Kind: observe.KindUpstreamRequest, At: base.Add(6 * time.Second), StatusClass: observe.Status5xx, DurationMS: 900, Outcome: observe.OutcomeError})
	r.handle(observe.Event{Kind: observe.KindRequest, At: base.Add(5 * time.Second), StatusClass: observe.Status2xx, Outcome: observe.OutcomeOK})
	r.handle(observe.Event{Kind: observe.KindRequest, At: base.Add(6 * time.Second), StatusClass: observe.Status5xx, Outcome: observe.OutcomeError})
	r.handle(observe.Event{Kind: observe.KindRequest, At: base.Add(6 * time.Second), StatusClass: observe.Status0, Outcome: observe.OutcomeCanceled})
	prevIn, prevOut := uint64(0), uint64(0)
	r.meter.AddEgress(2_000_000)
	r.SampleLiveBytesOnce(base.Add(7*time.Second), &prevIn, &prevOut)
	r.meter.AddEgress(500_000)
	r.SampleLiveBytesOnce(base.Add(8*time.Second), &prevIn, &prevOut)

	if _, ok := r.MinuteSample(base); ok {
		t.Fatal("open minute must not be sampled")
	}
	now = base.Add(61 * time.Second)
	s, ok := r.MinuteSample(base.Add(30 * time.Second))
	if !ok {
		t.Fatal("closed minute not sampled")
	}
	if !s.Start.Equal(base) || s.BootID != r.BootID() {
		t.Fatalf("identity = %v %q", s.Start, s.BootID)
	}
	if s.UpstreamRequests != 2 || s.UpstreamErrors != 1 || s.UpstreamLatencySumMS != 1020 || s.UpstreamLatencyMaxMS != 900 {
		t.Fatalf("upstream = %+v", s)
	}
	if s.BytesOut != 2_500_000 || s.PeakMbpsOut != 16 {
		t.Fatalf("bytes = %d peak = %v", s.BytesOut, s.PeakMbpsOut)
	}
	// Upstream attempts are not client requests; only KindRequest counts.
	if s.Requests != 3 || s.Errors != 1 {
		t.Fatalf("traffic = %+v", s)
	}
}

func TestMinuteSampleRejectsMinutesBeforeBoot(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	r := New(nil)
	r.started = base.Add(2 * time.Minute)
	r.now = func() time.Time { return base.Add(5 * time.Minute) }
	if _, ok := r.MinuteSample(base); ok {
		t.Fatal("minute before boot must not be sampled")
	}
}

func TestMediaBufferCompletionsAfterIsCursorOrdered(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	r := New(nil)
	r.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		r.mediaRecent.add(now, MediaBufferCompletionDTO{StreamID: idString(uint64(i + 1)), CompletedAt: now})
	}
	items, last, gap := r.MediaBufferCompletionsAfter(0, 2)
	if len(items) != 2 || last != 2 || gap {
		t.Fatalf("first page = %d %d %v", len(items), last, gap)
	}
	items, last, gap = r.MediaBufferCompletionsAfter(last, 10)
	if len(items) != 1 || items[0].StreamID != "3" || last != 3 || gap {
		t.Fatalf("second page = %+v %d %v", items, last, gap)
	}
	items, last, _ = r.MediaBufferCompletionsAfter(last, 10)
	if len(items) != 0 || last != 3 {
		t.Fatalf("drained page = %d %d", len(items), last)
	}
}
