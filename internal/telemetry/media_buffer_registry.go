package telemetry

import (
	"context"
	"time"
)

// MediaBufferAggregate is the complete bounded aggregate contract.
type MediaBufferAggregate struct {
	Enabled                  bool                   `json:"enabled"`
	Health                   MediaBufferHealth      `json:"health"`
	HealthReasons            []string               `json:"health_reasons"`
	HardBudgetBytes          int64                  `json:"hard_budget_bytes"`
	AllocatedBytes           int64                  `json:"allocated_bytes"`
	OwnedBytes               int64                  `json:"owned_bytes"`
	FreeBytes                int64                  `json:"free_bytes"`
	UnallocatedOptionalBytes int64                  `json:"unallocated_optional_bytes"`
	PrivateBaseBytes         int64                  `json:"private_base_bytes"`
	QueuedBytes              int64                  `json:"queued_bytes"`
	WritingBytes             int64                  `json:"writing_bytes"`
	ActiveRequests           int                    `json:"active_requests"`
	BaseOnlyRequests         int                    `json:"base_only_requests"`
	IndebtedRequests         int                    `json:"indebted_requests"`
	RequestDebtBytes         int64                  `json:"request_debt_bytes"`
	BufferAcquireCount       int                    `json:"buffer_acquire_count"`
	PoolContentionCount      int                    `json:"pool_contention_count"`
	ConsumerStarvationCount  int                    `json:"consumer_starvation_count"`
	UpstreamStallCount       int                    `json:"upstream_stall_count"`
	DownstreamStallCount     int                    `json:"downstream_stall_count"`
	CloseJoinStallCount      int                    `json:"close_join_stall_count"`
	WarningStreams           int                    `json:"warning_streams"`
	CriticalStreams          int                    `json:"critical_streams"`
	CompletionDrops          uint64                 `json:"completion_drops"`
	ObservedActiveRequests   int                    `json:"observed_active_requests"`
	UnobservedActiveRequests int                    `json:"unobserved_active_requests"`
	LiveRegistrationDrops    uint64                 `json:"live_registration_drops"`
	ObservationCompleteness  MediaBufferObservation `json:"observation_completeness"`
}

// MediaBufferPeaks contains independent maxima from committed cycles in a bucket.
// It is never a coherent allocation composition or a simultaneous population.
type MediaBufferPeaks struct {
	Health                  MediaBufferHealth `json:"health"`
	ActiveRequests          int               `json:"active_requests"`
	PoolContentionCount     int               `json:"pool_contention_count"`
	ConsumerStarvationCount int               `json:"consumer_starvation_count"`
	UpstreamStallCount      int               `json:"upstream_stall_count"`
	DownstreamStallCount    int               `json:"downstream_stall_count"`
	CloseJoinStallCount     int               `json:"close_join_stall_count"`
	WarningStreams          int               `json:"warning_streams"`
	CriticalStreams         int               `json:"critical_streams"`
	OwnedBytes              int64             `json:"-"` // durable history only
}

func (p *MediaBufferPeaks) observe(a MediaBufferAggregate) {
	p.OwnedBytes = max(p.OwnedBytes, a.OwnedBytes)
	if healthRank(a.Health) > healthRank(p.Health) {
		p.Health = a.Health
	}
	p.ActiveRequests = max(p.ActiveRequests, a.ActiveRequests)
	p.PoolContentionCount = max(p.PoolContentionCount, a.PoolContentionCount)
	p.ConsumerStarvationCount = max(p.ConsumerStarvationCount, a.ConsumerStarvationCount)
	p.UpstreamStallCount = max(p.UpstreamStallCount, a.UpstreamStallCount)
	p.DownstreamStallCount = max(p.DownstreamStallCount, a.DownstreamStallCount)
	p.CloseJoinStallCount = max(p.CloseJoinStallCount, a.CloseJoinStallCount)
	p.WarningStreams = max(p.WarningStreams, a.WarningStreams)
	p.CriticalStreams = max(p.CriticalStreams, a.CriticalStreams)
}
func healthRank(h MediaBufferHealth) int {
	switch h {
	case MediaBufferHealthCritical:
		return 5
	case MediaBufferHealthWarning:
		return 4
	case MediaBufferHealthHealthy:
		return 3
	case MediaBufferHealthIdle:
		return 2
	case MediaBufferHealthDisabled:
		return 1
	default:
		return 0
	}
}

type mediaBufferGaugeSlot struct {
	unit      int64
	present   bool
	aggregate MediaBufferAggregate
	peaks     MediaBufferPeaks
}
type mediaBufferGaugeRing struct {
	interval time.Duration
	slots    []mediaBufferGaugeSlot
}

func newMediaBufferGaugeRing(interval time.Duration, size int) *mediaBufferGaugeRing {
	return &mediaBufferGaugeRing{interval: interval, slots: make([]mediaBufferGaugeSlot, size)}
}
func (r *mediaBufferGaugeRing) unit(t time.Time) int64 {
	n := t.UnixNano()
	if n < 0 {
		n = 0
	}
	return n / int64(r.interval)
}
func (r *mediaBufferGaugeRing) put(t time.Time, a MediaBufferAggregate) {
	u := r.unit(t)
	i := int(u % int64(len(r.slots)))
	var peaks MediaBufferPeaks
	if r.slots[i].present && r.slots[i].unit == u {
		peaks = r.slots[i].peaks
	}
	peaks.observe(a)
	r.slots[i] = mediaBufferGaugeSlot{unit: u, present: true, aggregate: cloneAggregate(a), peaks: peaks}
}
func cloneAggregate(a MediaBufferAggregate) MediaBufferAggregate {
	if len(a.HealthReasons) > 0 {
		a.HealthReasons = append([]string(nil), a.HealthReasons...)
	} else {
		a.HealthReasons = []string{}
	}
	return a
}

// mediaBufferCompletionQueue is the bounded, sequenced handoff of completed
// streams to the history recorder. It keeps the newest capacity completions in
// a fixed backing slice; each push gets the next sequence number, so a reader
// that remembers the last sequence it saw can resume and detect overwritten
// entries. It never expires, filters or pages: the recorder decides what to
// persist.
type mediaBufferCompletionQueue struct {
	slots        []MediaBufferCompletionDTO
	start, count int
	// next is the sequence of the newest completion (0 before the first).
	next uint64
}

func newMediaBufferCompletionQueue(capacity int) *mediaBufferCompletionQueue {
	return &mediaBufferCompletionQueue{slots: make([]MediaBufferCompletionDTO, capacity)}
}

func (q *mediaBufferCompletionQueue) push(v MediaBufferCompletionDTO) {
	q.next++
	if q.count == len(q.slots) {
		q.slots[q.start] = v
		q.start = (q.start + 1) % len(q.slots)
		return
	}
	q.slots[(q.start+q.count)%len(q.slots)] = v
	q.count++
}

// after returns up to limit completions with a sequence greater than cursor,
// oldest first. last is the sequence of the last one returned (cursor when
// none). gap reports that completions after cursor were overwritten unread.
func (q *mediaBufferCompletionQueue) after(cursor uint64, limit int) (items []MediaBufferCompletionDTO, last uint64, gap bool) {
	last = cursor
	if cursor > q.next {
		// The cursor belongs to an earlier queue; read from the oldest entry.
		cursor = 0
	}
	first := q.next - uint64(q.count) + 1 // sequence of the oldest retained entry
	gap = first > cursor+1
	skip := 0
	if cursor >= first {
		skip = int(cursor - first + 1)
	}
	for i := skip; i < q.count && len(items) < limit; i++ {
		items = append(items, q.slots[(q.start+i)%len(q.slots)])
		last = first + uint64(i)
	}
	return items, last, gap
}

// SetMediaBufferProvider installs the controller's O(1) snapshot callback.
// It must be configured before Start; the callback is never invoked under a
// Registry, live-registry, ByteMeter, or completion lock.
func (r *Registry) SetMediaBufferProvider(provider MediaBufferControllerProvider) {
	if r == nil {
		return
	}
	r.mediaMu.Lock()
	r.mediaProvider = provider
	r.mediaMu.Unlock()
}

// SetMediaBufferTicker injects the one-second cadence for deterministic tests.
func (r *Registry) SetMediaBufferTicker(factory func() (<-chan time.Time, func())) {
	if r == nil || factory == nil {
		return
	}
	r.mediaMu.Lock()
	r.mediaTicker = factory
	r.mediaMu.Unlock()
}

func (r *Registry) sampleMediaBuffer(ctx context.Context) {
	r.mediaMu.RLock()
	factory := r.mediaTicker
	r.mediaMu.RUnlock()
	if factory == nil {
		return
	}
	ticks, stop := factory()
	if stop != nil {
		defer stop()
	}
	r.SampleMediaBufferOnce(r.sampleTime(time.Now()))
	for {
		select {
		case <-ctx.Done():
			r.SampleMediaBufferOnce(r.sampleTime(time.Now()))
			return
		case at, ok := <-ticks:
			if !ok {
				return
			}
			r.SampleMediaBufferOnce(r.sampleTime(at))
		}
	}
}

// SampleMediaBufferOnce commits at most one complete cycle to the actual bucket,
// drains bounded completions, and performs bounded terminal maintenance.
func (r *Registry) SampleMediaBufferOnce(at time.Time) bool {
	if r == nil {
		return false
	}
	at = at.UTC()
	r.mediaMu.RLock()
	provider := r.mediaProvider
	r.mediaMu.RUnlock()
	if provider == nil {
		r.drainMediaBufferCompletions(at)
		r.mediaBufferLive.CompactTerminal()
		return false
	}
	controller := provider()
	if !controller.Available {
		r.drainMediaBufferCompletions(at)
		r.mediaBufferLive.CompactTerminal()
		return false
	}
	aggregate := r.mediaBufferLive.aggregateCycle(controller, at)
	r.drainMediaBufferCompletions(at)
	r.mediaMu.Lock()
	r.mediaMin.put(at, aggregate)
	r.mediaLatest = cloneAggregate(aggregate)
	r.mediaLatestPresent = true
	r.mediaMu.Unlock()
	r.mediaBufferLive.CompactTerminal()
	return true
}

func (r *Registry) drainMediaBufferCompletions(now time.Time) {
	for i := 0; i < MediaBufferCompletionCapacity; i++ {
		c, ok := r.mediaBufferLive.TryCompletion()
		if !ok {
			break
		}
		dto := completionDTO(r.bootID, c, now)
		r.mediaMu.Lock()
		r.mediaDone.push(dto)
		r.mediaMu.Unlock()
	}
}

func (r *MediaBufferLiveRegistry) aggregateCycle(c MediaBufferControllerSnapshot, now time.Time) MediaBufferAggregate {
	a := MediaBufferAggregate{Enabled: c.Enabled, Health: MediaBufferHealthDisabled, HardBudgetBytes: nonNegative(c.HardBudgetBytes), AllocatedBytes: nonNegative(c.AllocatedBytes), OwnedBytes: nonNegative(c.OwnedBytes), FreeBytes: nonNegative(c.FreeBytes), UnallocatedOptionalBytes: nonNegative(c.UnallocatedOptionalBytes), PrivateBaseBytes: nonNegative(c.PrivateBaseBytes), ActiveRequests: c.ActiveRequests, BaseOnlyRequests: c.BaseOnlyRequests, IndebtedRequests: c.IndebtedRequests, RequestDebtBytes: nonNegative(c.RequestDebtBytes), CompletionDrops: r.CompletionDrops(), LiveRegistrationDrops: r.RegistrationDrops(), ObservationCompleteness: ObservationUnavailable}
	if c.HardBudgetBytes >= c.AllocatedBytes && c.AllocatedBytes >= 0 {
		a.UnallocatedOptionalBytes = c.HardBudgetBytes - c.AllocatedBytes
	}
	if !c.Enabled {
		a.HealthReasons = []string{}
		return a
	}
	if a.ActiveRequests < 0 {
		a.ActiveRequests = 0
	}
	a.PrivateBaseBytes = int64(a.ActiveRequests) * 32768
	a.Health = MediaBufferHealthIdle
	a.ObservationCompleteness = ObservationComplete
	reasons := [5]bool{}
	r.mu.RLock()
	for _, state := range r.slots {
		if a.ObservedActiveRequests >= c.ActiveRequests {
			break
		}
		s := state.MediaBufferLiveSnapshot()
		if s.Terminal {
			continue
		}
		a.ObservedActiveRequests++
		a.QueuedBytes += nonNegative(s.QueuedBytes)
		a.WritingBytes += nonNegative(s.WritingBytes)
		h := streamHealth(s, now)
		if h == MediaBufferHealthCritical {
			a.CriticalStreams++
			a.Health = MediaBufferHealthCritical
		} else if h == MediaBufferHealthWarning {
			a.WarningStreams++
			if a.Health != MediaBufferHealthCritical {
				a.Health = MediaBufferHealthWarning
			}
		} else if a.Health == MediaBufferHealthIdle {
			a.Health = MediaBufferHealthHealthy
		}
		if conditionReached(s, now, WaitBufferAcquire) {
			a.BufferAcquireCount++
		}
		if conditionReached(s, now, WaitPoolContention) {
			a.PoolContentionCount++
			reasons[3] = true
		}
		if conditionReached(s, now, WaitConsumerStarvation) {
			a.ConsumerStarvationCount++
			reasons[1] = true
		}
		if conditionReached(s, now, WaitUpstreamStall) {
			a.UpstreamStallCount++
			reasons[4] = true
		}
		if conditionReached(s, now, WaitDownstreamStall) {
			a.DownstreamStallCount++
			reasons[2] = true
		}
		if conditionReached(s, now, WaitCloseJoinStall) {
			a.CloseJoinStallCount++
			reasons[0] = true
		}
	}
	r.mu.RUnlock()
	a.UnobservedActiveRequests = c.ActiveRequests - a.ObservedActiveRequests
	if a.UnobservedActiveRequests > 0 {
		a.ObservationCompleteness = ObservationLimited
	}
	if c.ActiveRequests == 0 {
		a.Health = MediaBufferHealthIdle
	}
	names := []string{"close_join_stall", "consumer_starvation", "downstream_stall", "pool_contention", "upstream_stall"}
	a.HealthReasons = make([]string, 0, 5)
	for i, on := range reasons {
		if on {
			a.HealthReasons = append(a.HealthReasons, names[i])
		}
	}
	return a
}

func conditionReached(s MediaBufferLiveSnapshot, now time.Time, c MediaBufferWaitCondition) bool {
	if c == WaitBufferAcquire {
		return s.Producer.Value == 3 && conditionDuration(s, now, c) >= 2*time.Second
	}
	return streamHealthFor(s, now, c)
}

// MediaBufferAggregateSnapshot executes a fresh bounded provider/live scan.
func (r *Registry) MediaBufferAggregateSnapshot() MediaBufferAggregate {
	if r == nil {
		return MediaBufferAggregate{Health: MediaBufferHealthDisabled, ObservationCompleteness: ObservationUnavailable, HealthReasons: []string{}}
	}
	r.mediaMu.RLock()
	p := r.mediaProvider
	r.mediaMu.RUnlock()
	if p == nil {
		return MediaBufferAggregate{Health: MediaBufferHealthDisabled, ObservationCompleteness: ObservationUnavailable, HealthReasons: []string{}}
	}
	c := p()
	if !c.Available {
		return MediaBufferAggregate{Health: MediaBufferHealthDisabled, ObservationCompleteness: ObservationUnavailable, HealthReasons: []string{}}
	}
	return r.mediaBufferLive.aggregateCycle(c, r.now())
}

func (r *Registry) MediaBufferLivePage(cursor uint64, limit int) MediaBufferLivePageDTO {
	if limit <= 0 {
		limit = 50
	}
	raw := r.mediaBufferLive.Page(cursor, limit)
	now := r.now()
	items := make([]MediaBufferStream, 0, len(raw.Items))
	for _, state := range raw.Items {
		s := state.MediaBufferLiveSnapshot()
		if s.Terminal {
			continue
		}
		var bytesRead, bytesWritten int64
		if byteState, ok := state.(MediaBufferLiveByteState); ok {
			bytesRead, bytesWritten = byteState.MediaBufferLiveBytes()
		}
		items = append(items, mediaBufferStreamDTO(r.bootID, s, bytesRead, bytesWritten, now, r.started))
	}
	completeness := ObservationUnavailable
	r.mediaMu.RLock()
	if r.mediaLatestPresent {
		completeness = r.mediaLatest.ObservationCompleteness
	}
	r.mediaMu.RUnlock()
	return MediaBufferLivePageDTO{BootID: r.bootID, Items: items, NextCursor: idString(raw.NextCursor), HasMore: raw.HasMore, ObservationCompleteness: completeness}
}
func (r *Registry) MediaBufferStreamDetail(streamID uint64) (MediaBufferStream, bool) {
	state, ok := r.mediaBufferLive.Detail(streamID)
	if !ok {
		return MediaBufferStream{}, false
	}
	s := state.MediaBufferLiveSnapshot()
	if s.Terminal {
		return MediaBufferStream{}, false
	}
	var bytesRead, bytesWritten int64
	if byteState, ok := state.(MediaBufferLiveByteState); ok {
		bytesRead, bytesWritten = byteState.MediaBufferLiveBytes()
	}
	return mediaBufferStreamDTO(r.bootID, s, bytesRead, bytesWritten, r.now(), r.started), true
}
func completionDTO(boot string, c MediaBufferCompletion, now time.Time) MediaBufferCompletionDTO {
	s := c.Terminal
	completed := c.CompletedAt
	if completed.IsZero() {
		completed = now
	}
	outcome := MediaBufferOutcome(c.Outcome)
	if !validMediaBufferOutcome(outcome) {
		outcome = OutcomeSuccess
	}
	waits := MediaBufferWaits{BufferAcquire: s.Waits[0], PoolContention: s.Waits[1], ConsumerStarvation: s.Waits[2], UpstreamStall: s.Waits[3], DownstreamStall: s.Waits[4], CloseJoinStall: s.Waits[5]}
	duration := nonNegative(completed.Sub(s.StartedAt).Milliseconds())
	var transferID *string
	if s.TransferID != 0 {
		v := idString(s.TransferID)
		transferID = &v
	}
	return MediaBufferCompletionDTO{BootID: boot, StreamID: idString(s.StreamID), TransferID: transferID, UserID: sanitizeMediaBufferString(s.UserID), Username: sanitizeMediaBufferString(s.Username), Device: sanitizeMediaBufferString(s.Device), ItemID: sanitizeMediaBufferString(s.ItemID), SourceRef: sanitizeMediaBufferString(s.SourceRef), MediaMode: finiteMediaMode(s.MediaMode), FinalState: LifecycleClosing, FinalProducerState: ProducerDone, FinalConsumerState: ConsumerDone, FinalAllocationBlocker: BlockerNone, Outcome: outcome, StartedAt: s.StartedAt.UTC(), CompletedAt: completed.UTC(), DurationMS: duration, BytesRead: nonNegative(c.BytesRead), BytesWritten: nonNegative(c.BytesWritten), PeakOwnedBytes: nonNegative(s.PeakOwnedBytes), PeakDebtBytes: nonNegative(s.PeakDebtBytes), PeakQueuedBytes: nonNegative(s.PeakQueuedBytes), PeakWritingBytes: nonNegative(s.PeakWritingBytes), WaitsMS: sanitizeWaits(waits), InvariantObserved: c.InvariantObserved}
}
func sanitizeWaits(w MediaBufferWaits) MediaBufferWaits {
	values := []*MediaBufferWaitStat{&w.BufferAcquire, &w.PoolContention, &w.ConsumerStarvation, &w.UpstreamStall, &w.DownstreamStall, &w.CloseJoinStall}
	for _, v := range values {
		v.TotalMS = nonNegative(v.TotalMS)
		v.MaxMS = nonNegative(v.MaxMS)
	}
	return w
}
