package telemetry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
	"github.com/xxxbrian/emby-auth-gateway/internal/subtitles"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
)

const (
	sessionTTL  = 5 * time.Minute
	playbackTTL = 90 * time.Second

	// heapSampleInterval reuses one heap reading across the /live frames of
	// every connected admin tab.
	heapSampleInterval = time.Second

	// The rings hold only what /live and the history recorder read: the 1s
	// ring covers the 10s rates plus the 1s peaks of minutes the recorder has
	// not flushed yet; the 1m ring covers the 15m rates and recorder lag.
	// Charts come from persisted history, never from these rings.
	secBuckets = 300
	minBuckets = 60

	// Rate windows.
	rpsWindowSec       = 10
	trafficWindowSec   = 10
	rejectWindowMin    = 5
	errorWindowMin     = 15
	reliabilityWindowM = 5

	stoppedPlaybackCapacity = 1024
)

// Registry consumes observe events and maintains in-memory metrics.
// Live forwarded bandwidth is driven by ByteMeter (atomic totals + 1s sampler),
// not by end-of-transfer observe events.
type Registry struct {
	emitter         *observe.Emitter
	meter           *ByteMeter
	mediaBufferLive *MediaBufferLiveRegistry
	bootID          string
	started         time.Time
	now             func() time.Time

	mu sync.RWMutex

	sessions  map[string]*sessionState
	playbacks map[string]*playbackState
	upstream  upstreamState

	// heapMu serializes the heap check-and-refresh as a leaf lock so /live
	// frames share one reading.
	heapMu        sync.Mutex
	heapSampledAt time.Time
	lastHeap      uint64
	heapSample    func() uint64

	// stopped hands explicitly stopped playbacks (with their final report)
	// to the history recorder, so playbacks shorter than one recorder tick
	// and the final position are never lost.
	stopped *Handoff[Playback]

	sec *timeRing
	min *timeRing

	startedSampling atomic.Bool

	mediaMu            sync.RWMutex
	mediaProvider      MediaBufferControllerProvider
	mediaMin           *mediaBufferGaugeRing
	mediaDone          *mediaBufferCompletionQueue
	mediaTicker        func() (<-chan time.Time, func())
	mediaLatest        MediaBufferAggregate
	mediaLatestPresent bool
	transcodeMu        sync.RWMutex
	transcodeProvider  func() transcode.Observation
	subtitleMu         sync.RWMutex
	subtitleProvider   func() subtitles.Snapshot
}

// New creates a Registry bound to emitter. A nil emitter is allowed.
// ByteMeter is always created for live bandwidth sampling.
func New(emitter *observe.Emitter) *Registry {
	bootID := newBootID()
	return &Registry{
		emitter:         emitter,
		meter:           NewByteMeter(),
		mediaBufferLive: newMediaBufferLiveRegistry(bootID),
		bootID:          bootID,
		started:         time.Now().UTC(),
		now:             func() time.Time { return time.Now().UTC() },
		heapSample:      readHeapBytes,
		sessions:        make(map[string]*sessionState),
		playbacks:       make(map[string]*playbackState),
		stopped:         NewHandoff[Playback](stoppedPlaybackCapacity),
		sec:             newTimeRing(time.Second, secBuckets),
		min:             newTimeRing(time.Minute, minBuckets),
		mediaMin:        newMediaBufferGaugeRing(time.Minute, minBuckets),
		mediaDone:       newMediaBufferCompletionQueue(MediaBufferCompletionCapacity),
		mediaTicker: func() (<-chan time.Time, func()) {
			ticker := time.NewTicker(time.Second)
			return ticker.C, ticker.Stop
		},
	}
}

// BootID returns the immutable process telemetry boot identity.
func (r *Registry) BootID() string {
	if r == nil {
		return ""
	}
	return r.bootID
}

// MediaBufferLive returns the preallocated Phase 1 live registry. Merely
// constructing it does not enable gateway observation.
func (r *Registry) MediaBufferLive() *MediaBufferLiveRegistry {
	if r == nil {
		return nil
	}
	return r.mediaBufferLive
}

// Meter returns the live byte meter (never nil for a non-nil Registry).
func (r *Registry) Meter() *ByteMeter {
	if r == nil {
		return nil
	}
	return r.meter
}

func newBootID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return hex.EncodeToString([]byte(time.Now().UTC().Format("150405.000000000")))
	}
	return hex.EncodeToString(b[:])
}

// Start consumes observations and runs the samplers until ctx is done or the
// emitter has been closed and drained. It joins the samplers before returning.
// The composition root owns the single call: only the first call runs the
// consumer, and there is no supported second owner.
func (r *Registry) Start(ctx context.Context) {
	if r == nil || !r.startedSampling.CompareAndSwap(false, true) {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	var samplers sync.WaitGroup
	samplers.Go(func() { r.sampleLiveBytes(ctx) })
	samplers.Go(func() { r.sampleMediaBuffer(ctx) })
	defer func() {
		cancel()
		samplers.Wait()
	}()
	events := r.emitter.Events()
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			r.handle(event)
		}
	}
}

// sampleLiveBytes moves cumulative ByteMeter totals into 1s/1m rings once per second.
// This is the sole source of Traffic.Mbps* / series bandwidth (not PhaseEnd events).
// prev starts at 0 so bytes written before the sampler goroutine starts are not lost.
func (r *Registry) sampleLiveBytes(ctx context.Context) {
	if r == nil || r.meter == nil {
		return
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var prevIn, prevOut uint64
	// First sample immediately so early traffic is not discarded until the first tick.
	r.SampleLiveBytesOnce(r.sampleTime(time.Now()), &prevIn, &prevOut)
	for {
		select {
		case <-ctx.Done():
			r.SampleLiveBytesOnce(r.sampleTime(time.Now()), &prevIn, &prevOut)
			return
		case now := <-ticker.C:
			r.SampleLiveBytesOnce(r.sampleTime(now), &prevIn, &prevOut)
		}
	}
}

func (r *Registry) sampleTime(fallback time.Time) time.Time {
	if r != nil && r.now != nil {
		return r.now()
	}
	return fallback.UTC()
}

// SampleLiveBytesOnce applies one meter→ring sample. Used by the sampler and tests.
// prev* are updated in place. Delayed ticks attribute the full multi-second delta
// to the sample timestamp (documented trade-off vs splitting buckets).
// Body failures are not sampled here: the request that carried the body is
// counted once, with its final outcome, by its KindRequest event.
func (r *Registry) SampleLiveBytesOnce(at time.Time, prevIn, prevOut *uint64) {
	if r == nil || r.meter == nil || prevIn == nil || prevOut == nil {
		return
	}
	in, out := r.meter.Totals()
	dIn := int64(in - *prevIn)
	dOut := int64(out - *prevOut)
	*prevIn, *prevOut = in, out
	if dIn < 0 {
		dIn = 0
	}
	if dOut < 0 {
		dOut = 0
	}
	if dIn == 0 && dOut == 0 {
		return
	}
	at = at.UTC()
	r.mu.Lock()
	fn := func(c *counters) {
		c.BytesIn += dIn
		c.BytesOut += dOut
	}
	r.sec.add(at, fn)
	r.min.add(at, fn)
	r.mu.Unlock()
}

// NoteSessionActivity records request activity for session liveness (5m TTL).
// IP is stored for current-state only and never used as a series label.
func (r *Registry) NoteSessionActivity(sessionID, userID, username, device, ip string) {
	if r == nil || sessionID == "" {
		return
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.sessions[sessionID]
	if s == nil {
		s = &sessionState{SessionID: sessionID}
		r.sessions[sessionID] = s
	}
	s.UserID = firstNonEmpty(userID, s.UserID)
	s.Username = firstNonEmpty(username, s.Username)
	s.Device = firstNonEmpty(device, s.Device)
	s.IP = firstNonEmpty(ip, s.IP)
	s.LastSeen = now
}

// ActiveSessionCount returns sessions with last_seen within 5 minutes.
func (r *Registry) ActiveSessionCount() int {
	if r == nil {
		return 0
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.expireLocked(now)
	return len(r.sessions)
}

// ActivePlaybacks returns currently active playbacks (90s TTL).
func (r *Registry) ActivePlaybacks() []Playback {
	if r == nil {
		return nil
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.expireLocked(now)
	out := make([]Playback, 0, len(r.playbacks))
	for _, p := range r.playbacks {
		out = append(out, p.Playback)
	}
	return out
}

// ActiveTransfers returns open media transfers from the live byte meter.
func (r *Registry) ActiveTransfers() []Transfer {
	if r == nil {
		return nil
	}
	return r.meter.ActiveTransfers()
}

// DrainEndedTransfers returns up to limit finished transfers, oldest first,
// with their final byte counts (see ByteMeter.DrainEnded).
func (r *Registry) DrainEndedTransfers(limit int) []TransferEnd {
	if r == nil {
		return nil
	}
	return r.meter.DrainEnded(limit)
}

// DrainStoppedPlaybacks returns up to limit explicitly stopped playbacks,
// oldest first, each carrying its final report.
func (r *Registry) DrainStoppedPlaybacks(limit int) []Playback {
	if r == nil {
		return nil
	}
	return r.stopped.Drain(limit)
}

// HandoffDrops counts ended transfers and stopped playbacks dropped because
// their handoff queue was full.
func (r *Registry) HandoffDrops() uint64 {
	if r == nil {
		return 0
	}
	return r.stopped.Drops() + r.meter.EndedDrops()
}

// LiveSnapshot returns a race-safe current-state metrics snapshot.
func (r *Registry) LiveSnapshot() Snapshot {
	if r == nil {
		return Snapshot{}
	}
	now := r.now()
	audio := r.TranscodingSnapshot().Aggregate

	goroutines := runtime.NumGoroutine()
	heap := r.heapBytes(now)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.expireLocked(now)

	sec10 := r.sec.sum(now, rpsWindowSec)
	min5 := r.min.sum(now, rejectWindowMin)
	min15 := r.min.sum(now, errorWindowMin)
	minRel := r.min.sum(now, reliabilityWindowM)

	var drops uint64
	if r.emitter != nil {
		drops = r.emitter.Drops()
	}

	uptime := int64(now.Sub(r.started).Seconds())
	if uptime < 0 {
		uptime = 0
	}

	return Snapshot{
		TS:        now,
		BootID:    r.bootID,
		UptimeSec: uptime,
		Upstream:  r.upstreamSnapshotLocked(),
		Capacity: CapacityStatus{
			ActivePlaybacks:      len(r.playbacks),
			ActiveMediaTransfers: r.activeTransferCountLocked(),
			ActiveSessions:       len(r.sessions),
			Rejects5m:            min5.Rejects,
			RejectRate5m:         rate(min5.Rejects, min5.Requests),
		},
		// Traffic Mbps* is a rolling ~10s average of live-sampled downstream/upstream
		// body bytes (from ByteMeter), not end-of-transfer totals.
		Traffic: TrafficStatus{
			RPS:          float64(sec10.Requests) / float64(rpsWindowSec),
			MbpsIn:       bitsPerSec(sec10.BytesIn, trafficWindowSec),
			MbpsOut:      bitsPerSec(sec10.BytesOut, trafficWindowSec),
			ErrorRate15m: rate(min15.Errors, min15.Requests),
		},
		Reliability: ReliabilityStatus{
			UserdataWriteFail5m: minRel.UserdataFails,
			OverlayFail5m:       minRel.OverlayFails,
			TelemetryDrops:      drops,
		},
		Runtime: RuntimeStatus{
			Goroutines: goroutines,
			HeapBytes:  heap,
		},
		Transcoding: audio,
	}
}

func (r *Registry) upstreamSnapshotLocked() UpstreamStatus {
	authState := r.upstream.AuthState
	if authState == "" {
		authState = AuthStateUnknown
	}
	u := UpstreamStatus{
		LastStatusClass: r.upstream.LastStatusClass,
		LastErrorKind:   r.upstream.LastErrorKind,
		LastLatencyMS:   r.upstream.LastLatencyMS,
		AuthState:       authState,
		LastAuthError:   r.upstream.LastAuthError,
	}
	if r.upstream.HasLastOK {
		t := r.upstream.LastOKAt
		u.LastOKAt = &t
	}
	if r.upstream.HasLastError {
		t := r.upstream.LastErrorAt
		u.LastErrorAt = &t
	}
	if r.upstream.HasLastAuth {
		t := r.upstream.LastAuthAt
		u.LastAuthAt = &t
	}
	return u
}

func (r *Registry) handle(ev observe.Event) {
	at := ev.At
	if at.IsZero() {
		at = r.now()
	} else {
		at = at.UTC()
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.expireLocked(at)

	// Only KindRequest counts requests and errors: one event per client
	// request with its final status. Upstream attempts, auth refreshes,
	// logins and rejects are tracked by their own counters.
	switch ev.Kind {
	case observe.KindRequest:
		r.recordRequestLocked(at, ev)
		r.touchSessionLocked(at, ev)
	case observe.KindSession, observe.KindAuthLogin:
		r.touchSessionLocked(at, ev)
	case observe.KindUpstreamRequest:
		r.recordUpstreamLocked(at, ev)
	case observe.KindUpstreamAuthRefresh:
		r.recordUpstreamAuthLocked(at, ev)
	case observe.KindCapacityReject:
		r.recordRejectLocked(at)
	case observe.KindPlayback:
		r.recordPlaybackLocked(at, ev)
	case observe.KindReliability:
		r.recordReliabilityLocked(at, ev)
	}

	// Sample active playback gauge into the current second bucket.
	active := int64(len(r.playbacks))
	r.sec.add(at, func(c *counters) {
		if active > c.PlaybacksMax {
			c.PlaybacksMax = active
		}
	})
	r.min.add(at, func(c *counters) {
		if active > c.PlaybacksMax {
			c.PlaybacksMax = active
		}
	})
}

// recordRequestLocked counts one finished client request. It is an error
// when the gateway answered 5xx or failed the response after committing it;
// a request the client abandoned is not an error.
func (r *Registry) recordRequestLocked(at time.Time, ev observe.Event) {
	failed := requestFailed(ev)
	fn := func(c *counters) {
		c.Requests++
		if failed {
			c.Errors++
		}
	}
	r.sec.add(at, fn)
	r.min.add(at, fn)
}

func (r *Registry) touchSessionLocked(at time.Time, ev observe.Event) {
	if ev.SessionID == "" {
		return
	}
	s := r.sessions[ev.SessionID]
	if s == nil {
		s = &sessionState{SessionID: ev.SessionID}
		r.sessions[ev.SessionID] = s
	}
	s.UserID = firstNonEmpty(ev.UserID, s.UserID)
	s.Username = firstNonEmpty(ev.Username, s.Username)
	s.Device = firstNonEmpty(ev.Device, s.Device)
	s.LastSeen = at
}

// recordRejectLocked counts a capacity rejection. The rejected request
// itself is counted by its KindRequest event.
func (r *Registry) recordRejectLocked(at time.Time) {
	fn := func(c *counters) { c.Rejects++ }
	r.sec.add(at, fn)
	r.min.add(at, fn)
}

func (r *Registry) recordReliabilityLocked(at time.Time, ev observe.Event) {
	var fn func(c *counters)
	switch ev.ErrorKind {
	case observe.ReliabilityUserdataWrite:
		fn = func(c *counters) { c.UserdataFails++ }
	case observe.ReliabilityOverlay:
		fn = func(c *counters) { c.OverlayFails++ }
	default:
		return
	}
	r.sec.add(at, fn)
	r.min.add(at, fn)
}

func (r *Registry) recordUpstreamLocked(at time.Time, ev observe.Event) {
	failed := isErrorOutcome(ev) || isErrorStatus(ev.StatusClass)
	latency := ev.DurationMS
	if latency < 0 {
		latency = 0
	}
	latencyFn := func(c *counters) {
		c.UpstreamRequests++
		c.UpstreamLatencySumMS += latency
		if latency > c.UpstreamLatencyMaxMS {
			c.UpstreamLatencyMaxMS = latency
		}
		if failed {
			c.UpstreamErrors++
		}
	}
	r.sec.add(at, latencyFn)
	r.min.add(at, latencyFn)
	r.upstream.LastStatusClass = ev.StatusClass
	r.upstream.LastLatencyMS = ev.DurationMS
	if isErrorOutcome(ev) || isErrorStatus(ev.StatusClass) {
		r.upstream.LastErrorAt = at
		r.upstream.HasLastError = true
		r.upstream.LastErrorKind = firstNonEmpty(ev.ErrorKind, ev.Outcome)
	} else {
		r.upstream.LastOKAt = at
		r.upstream.HasLastOK = true
		r.upstream.LastErrorKind = ""
	}
	// Managed backend requests after Ensure/header rewrite: 2xx means the
	// configured identity was accepted. Network errors, 5xx, and ordinary 4xx
	// do not change auth state.
	if ev.StatusClass == observe.Status2xx {
		r.markAuthHealthyLocked(at)
	}
}

func (r *Registry) recordUpstreamAuthLocked(at time.Time, ev observe.Event) {
	if isErrorOutcome(ev) || isErrorStatus(ev.StatusClass) {
		// Explicit confirmed auth/refresh failure only.
		r.upstream.AuthState = AuthStateFailing
		r.upstream.LastAuthError = stableAuthError(ev.ErrorKind)
		r.upstream.LastErrorAt = at
		r.upstream.HasLastError = true
		r.upstream.LastErrorKind = r.upstream.LastAuthError
	} else {
		r.markAuthHealthyLocked(at)
		r.upstream.LastOKAt = at
		r.upstream.HasLastOK = true
	}
	if ev.DurationMS > 0 {
		r.upstream.LastLatencyMS = ev.DurationMS
	}
	if ev.StatusClass != "" {
		r.upstream.LastStatusClass = ev.StatusClass
	}
}

// markAuthHealthyLocked records confirmed managed-backend auth acceptance.
// Caller must hold r.mu.
func (r *Registry) markAuthHealthyLocked(at time.Time) {
	r.upstream.AuthState = AuthStateHealthy
	r.upstream.LastAuthAt = at
	r.upstream.HasLastAuth = true
	r.upstream.LastAuthError = ""
}

// stableAuthError maps an observation ErrorKind to a bounded wire code.
func stableAuthError(kind string) string {
	switch kind {
	case AuthErrorAuthUnavailable:
		return AuthErrorAuthUnavailable
	default:
		return AuthErrorRefreshFailed
	}
}

func (r *Registry) recordPlaybackLocked(at time.Time, ev observe.Event) {
	key := playbackKey(ev)
	if key == "" {
		return
	}
	event := strings.ToLower(strings.TrimSpace(ev.PlaybackEvent))
	if ev.Outcome == observe.OutcomeDenied {
		delete(r.playbacks, key)
		return
	}
	if event == observe.PlaybackStopped {
		if p := r.playbacks[key]; p != nil {
			final := p.Playback
			if ev.PositionTicks > 0 {
				final.PositionTicks = ev.PositionTicks
			}
			final.LastSeen = at
			r.stopped.Push(final)
			delete(r.playbacks, key)
		}
		return
	}
	p := r.playbacks[key]
	if p == nil {
		p = &playbackState{Playback: Playback{
			SourceRef: ev.SourceRef,
			SessionID: ev.SessionID,
			UserID:    ev.UserID,
			Username:  ev.Username,
			Device:    ev.Device,
			ItemID:    ev.ItemID,
			ItemName:  ev.ItemName,
			StartedAt: at,

			StartPositionTicks: max(0, ev.PositionTicks),
		}}
		r.playbacks[key] = p
	}
	p.SessionID = firstNonEmpty(ev.SessionID, p.SessionID)
	p.UserID = firstNonEmpty(ev.UserID, p.UserID)
	p.Username = firstNonEmpty(ev.Username, p.Username)
	p.Device = firstNonEmpty(ev.Device, p.Device)
	p.ItemID = firstNonEmpty(ev.ItemID, p.ItemID)
	p.ItemName = firstNonEmpty(ev.ItemName, p.ItemName)
	if ev.PositionTicks > 0 || event == observe.PlaybackProgress || event == observe.PlaybackPlaying {
		p.PositionTicks = ev.PositionTicks
	}
	p.IsPaused = ev.IsPaused
	if ev.PlayMethod != "" {
		p.PlayMethod = ev.PlayMethod
	}
	if ev.RunTimeTicks > 0 {
		p.RunTimeTicks = ev.RunTimeTicks
	}
	// PlaySessionId is optional on progress reports and clients omit it at
	// times; an omitted id must not clear a conversion reference. A report
	// that explicitly carries upstream playback identity positively ends the
	// conversion, and so does a playing report with no conversion id, since
	// playing starts a fresh playback session. A different conversion id
	// replaces the reference and a stop removes the playback entirely.
	if ev.PlaySessionID != "" {
		p.Transcoding = &TranscodingReference{BootID: r.bootID, JobID: ev.PlaySessionID}
	} else if ev.UpstreamPlayback || event == observe.PlaybackPlaying {
		p.Transcoding = nil
	}
	p.LastSeen = at

	if ev.SessionID != "" {
		s := r.sessions[ev.SessionID]
		if s == nil {
			s = &sessionState{SessionID: ev.SessionID}
			r.sessions[ev.SessionID] = s
		}
		s.UserID = firstNonEmpty(ev.UserID, s.UserID)
		s.Username = firstNonEmpty(ev.Username, s.Username)
		s.Device = firstNonEmpty(ev.Device, s.Device)
		s.LastSeen = at
	}
}

// activeTransferCountLocked returns the live meter transfer count. Caller
// may hold r.mu; the meter uses its own lock.
func (r *Registry) activeTransferCountLocked() int {
	return r.meter.ActiveTransferCount()
}

// heapBytes returns the cached heap reading, refreshed at most once per
// interval. /live builds a frame per admin tab every 2s; ReadMemStats would
// stop the world for each of them, so the whole check-and-refresh runs under a
// leaf lock and waiters reuse the reading the first caller produced.
func (r *Registry) heapBytes(now time.Time) uint64 {
	r.heapMu.Lock()
	defer r.heapMu.Unlock()
	if !r.heapSampledAt.IsZero() && now.Sub(r.heapSampledAt) < heapSampleInterval {
		return r.lastHeap
	}
	if r.heapSample != nil {
		r.lastHeap = r.heapSample()
	}
	r.heapSampledAt = now
	return r.lastHeap
}

func readHeapBytes() uint64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

func (r *Registry) expireLocked(now time.Time) {
	sessionCutoff := now.Add(-sessionTTL)
	for id, s := range r.sessions {
		if s.LastSeen.Before(sessionCutoff) {
			delete(r.sessions, id)
		}
	}
	playbackCutoff := now.Add(-playbackTTL)
	for id, p := range r.playbacks {
		if p.LastSeen.Before(playbackCutoff) {
			delete(r.playbacks, id)
		}
	}
}

func playbackKey(ev observe.Event) string {
	switch {
	case ev.SessionID != "" && ev.ItemID != "":
		return ev.SessionID + "\x00" + ev.ItemID
	case ev.SessionID != "":
		return "s:" + ev.SessionID
	case ev.UserID != "" && ev.ItemID != "":
		return ev.UserID + "\x00" + ev.ItemID
	case ev.ItemID != "":
		return "i:" + ev.ItemID
	default:
		return ""
	}
}

func isErrorOutcome(ev observe.Event) bool {
	switch ev.Outcome {
	case observe.OutcomeError, observe.OutcomeTimeout:
		return true
	case observe.OutcomeDenied:
		return true
	default:
		return isErrorStatus(ev.StatusClass)
	}
}

func isErrorStatus(class string) bool {
	switch class {
	case observe.Status5xx, observe.Status0:
		return true
	default:
		return false
	}
}

// requestFailed reports whether a KindRequest event is an error: an explicit
// error or timeout outcome, or (without an outcome) a 5xx/aborted status.
func requestFailed(ev observe.Event) bool {
	switch ev.Outcome {
	case observe.OutcomeError, observe.OutcomeTimeout:
		return true
	case "":
		return isErrorStatus(ev.StatusClass)
	default:
		return false
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func rate(num, den int64) float64 {
	if den <= 0 {
		if num <= 0 {
			return 0
		}
		return 1
	}
	return float64(num) / float64(den)
}

func bitsPerSec(bytes int64, windowSec int) float64 {
	if windowSec <= 0 {
		return 0
	}
	return float64(bytes) * 8 / float64(windowSec) / 1_000_000
}
