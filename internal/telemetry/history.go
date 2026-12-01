package telemetry

import "time"

// MinuteSample is the complete in-memory record of one closed UTC minute. It is
// a read-only projection for durable history writers; producing it never
// changes metrics, buffering, or proxy behavior.
type MinuteSample struct {
	Start  time.Time
	BootID string

	Requests      int64
	Errors        int64
	Rejects       int64
	UserdataFails int64
	OverlayFails  int64
	BytesIn       int64
	BytesOut      int64
	// Peak one-second rates inside the minute; zero when the 1s ring no
	// longer retains the minute.
	PeakMbpsIn  float64
	PeakMbpsOut float64

	UpstreamRequests     int64
	UpstreamErrors       int64
	UpstreamLatencySumMS int64
	UpstreamLatencyMaxMS int64

	PlaybacksPeak int64

	// Buffer is nil when no media-buffer cycle was committed in the minute.
	Buffer *MinuteBufferSample
}

// MinuteBufferSample carries independent per-minute media-buffer maxima plus
// the last committed budget. Fields are never a coherent composition.
type MinuteBufferSample struct {
	Health              MediaBufferHealth
	BudgetBytes         int64
	OwnedBytesPeak      int64
	ActivePeak          int
	WarningPeak         int
	CriticalPeak        int
	UpstreamStallPeak   int
	DownstreamStallPeak int
	ContentionPeak      int
	StarvationPeak      int
}

// MinuteSample returns the retained metrics for the UTC minute containing
// start. ok is false when the minute is still open, predates this boot, or has
// left the in-memory minute ring.
func (r *Registry) MinuteSample(start time.Time) (MinuteSample, bool) {
	if r == nil {
		return MinuteSample{}, false
	}
	start = start.UTC().Truncate(time.Minute)
	now := r.now()
	if !now.After(start.Add(time.Minute)) || start.Add(time.Minute).Before(r.started) {
		return MinuteSample{}, false
	}
	sample := MinuteSample{Start: start, BootID: r.bootID}

	r.mu.Lock()
	r.min.advanceTo(r.min.unit(now))
	r.sec.advanceTo(r.sec.unit(now))
	c, ok := r.min.at(start)
	if !ok {
		r.mu.Unlock()
		return MinuteSample{}, false
	}
	var peakIn, peakOut int64
	for s := 0; s < 60; s++ {
		if sc, ok := r.sec.at(start.Add(time.Duration(s) * time.Second)); ok {
			peakIn = max(peakIn, sc.BytesIn)
			peakOut = max(peakOut, sc.BytesOut)
		}
	}
	r.mu.Unlock()

	sample.Requests, sample.Errors, sample.Rejects = c.Requests, c.Errors, c.Rejects
	sample.UserdataFails, sample.OverlayFails = c.UserdataFails, c.OverlayFails
	sample.BytesIn, sample.BytesOut = c.BytesIn, c.BytesOut
	sample.PeakMbpsIn = float64(peakIn) * 8 / 1_000_000
	sample.PeakMbpsOut = float64(peakOut) * 8 / 1_000_000
	sample.UpstreamRequests, sample.UpstreamErrors = c.UpstreamRequests, c.UpstreamErrors
	sample.UpstreamLatencySumMS, sample.UpstreamLatencyMaxMS = c.UpstreamLatencySumMS, c.UpstreamLatencyMaxMS
	sample.PlaybacksPeak = c.PlaybacksMax

	r.mediaMu.RLock()
	unit := r.mediaMin.unit(start)
	slot := r.mediaMin.slots[int(unit%int64(len(r.mediaMin.slots)))]
	r.mediaMu.RUnlock()
	if slot.present && slot.unit == unit {
		p := slot.peaks
		sample.Buffer = &MinuteBufferSample{
			Health:              p.Health,
			BudgetBytes:         slot.aggregate.HardBudgetBytes,
			OwnedBytesPeak:      p.OwnedBytes,
			ActivePeak:          p.ActiveRequests,
			WarningPeak:         p.WarningStreams,
			CriticalPeak:        p.CriticalStreams,
			UpstreamStallPeak:   p.UpstreamStallCount,
			DownstreamStallPeak: p.DownstreamStallCount,
			ContentionPeak:      p.PoolContentionCount,
			StarvationPeak:      p.ConsumerStarvationCount,
		}
	}
	return sample, true
}

// MediaBufferCompletionsAfter returns retained completions whose sequence is
// greater than after, oldest first, up to limit. last is the highest sequence
// returned (or after when none). gap reports that completions after the cursor
// were evicted before they could be read.
func (r *Registry) MediaBufferCompletionsAfter(after uint64, limit int) (items []MediaBufferCompletionDTO, last uint64, gap bool) {
	last = after
	if r == nil {
		return nil, last, false
	}
	if limit <= 0 || limit > MediaBufferCompletionCapacity {
		limit = MediaBufferCompletionCapacity
	}
	now := r.now()
	r.drainMediaBufferCompletions(now)
	r.mediaMu.Lock()
	defer r.mediaMu.Unlock()
	ring := r.mediaRecent
	ring.expire(now)
	gap = ring.evictedThrough > after
	for i := 0; i < ring.count && len(items) < limit; i++ {
		x := ring.slots[(ring.start+i)%len(ring.slots)]
		if x.sequence <= after {
			continue
		}
		items = append(items, x.value)
		last = max(last, x.sequence)
	}
	return items, last, gap
}

// ActiveTranscodes returns the running plus queued gateway audio transcodes.
func (r *Registry) ActiveTranscodes() int {
	a := r.TranscodingSnapshot().Aggregate
	return a.Running + a.Queued + a.Preparing
}

// ActiveTransferCount returns the live media transfer count.
func (r *Registry) ActiveTransferCount() int {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.activeTransferCountLocked()
}
