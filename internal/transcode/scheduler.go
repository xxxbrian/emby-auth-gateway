//go:build unix

package transcode

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"
)

const (
	lookaheadSegments      = 4
	defaultPreemptDelay    = 100 * time.Millisecond
	defaultParkDelay       = 15 * time.Second
	defaultUnpreparedTTL   = 2 * time.Minute
	retryCooldownThreshold = 3
	baseRetryBackoff       = 250 * time.Millisecond
	maxRetryBackoff        = 2 * time.Second
)

// errTrackMismatch classifies an init-segment track change as a deterministic
// ErrSource failure while preserving ErrSource matching at callers.
var errTrackMismatch = fmt.Errorf("%w: output tracks changed", ErrSource)

type runtimeDeps struct {
	run             func(context.Context, runSpec) error
	probe           func(context.Context, Source, Stream) (Timeline, error)
	now             func() time.Time
	preemptDelay    time.Duration
	parkDelay       time.Duration
	unpreparedTTL   time.Duration
	maxJobsPerOwner int
	retryBackoff    func(int) time.Duration
}

type runClaim struct {
	job           *job
	start         int
	generation    uint64
	ctx           context.Context
	cancel        context.CancelCauseFunc
	inputKey      string
	inputHandlers sync.WaitGroup
}

func defaultRuntimeDeps(cfg Config) runtimeDeps {
	return runtimeDeps{
		run:             func(ctx context.Context, spec runSpec) error { return runFFmpeg(ctx, cfg.FFmpegPath, spec) },
		probe:           ReadTimeline,
		now:             time.Now,
		preemptDelay:    defaultPreemptDelay,
		parkDelay:       min(defaultParkDelay, cfg.WorkTimeout),
		unpreparedTTL:   min(defaultUnpreparedTTL, cfg.IdleTTL),
		maxJobsPerOwner: defaultMaxJobsPerOwner(cfg.MaxJobs),
		retryBackoff:    defaultRetryBackoff,
	}
}

func defaultMaxJobsPerOwner(maxJobs int) int {
	if maxJobs <= 2 {
		return max(1, maxJobs)
	}
	return min(4, max(2, maxJobs/2))
}
func defaultRetryBackoff(failures int) time.Duration {
	if failures >= retryCooldownThreshold {
		return maxRetryBackoff
	}
	return baseRetryBackoff << max(0, failures-1)
}
func isTerminalError(err error) bool {
	return errors.Is(err, ErrIndex) || errors.Is(err, ErrUnsupported) || errors.Is(err, errTrackMismatch)
}
func stopTimer(t **time.Timer) {
	if *t != nil {
		(*t).Stop()
		*t = nil
	}
}
func (m *Manager) now() time.Time {
	if m.deps.now != nil {
		return m.deps.now()
	}
	return time.Now()
}
func (m *Manager) signalQueue() {
	select {
	case m.queueWake <- struct{}{}:
	default:
	}
}

// recordFailureLocked applies deterministic vs bounded transient failure state under m.mu.
func (m *Manager) recordFailureLocked(j *job, err error) {
	j.failure = errorCode(err)
	if isTerminalError(err) {
		j.terminalFailure, j.state = j.failure, "failed"
		return
	}
	j.transientFailures = min(j.transientFailures+1, retryCooldownThreshold)
	j.state, j.retryAfter = "ready", m.now().Add(m.deps.retryBackoff(j.transientFailures))
}

// enqueueLocked appends j to the bounded FIFO queue if it has live work.
func (m *Manager) enqueueLocked(j *job) {
	if j.closed || j.queued || j.run != nil || !j.everPrepared || j.terminalFailure != "" || m.selectStartLocked(j) < 0 {
		return
	}
	stopTimer(&j.retryTimer)
	j.queued, j.state = true, "queued"
	m.queue = append(m.queue, j)
	m.signalQueue()
	for _, other := range m.jobs {
		if other != j && other.waitingHorizon {
			changed(other)
		}
	}
}

// scheduleLocked enqueues j immediately or once its transient retry backoff elapses.
func (m *Manager) scheduleLocked(j *job) {
	if j.closed || j.queued || j.run != nil || !j.everPrepared || j.terminalFailure != "" || m.selectStartLocked(j) < 0 {
		return
	}
	now := m.now()
	if j.retryAfter.IsZero() || !now.Before(j.retryAfter) {
		m.enqueueLocked(j)
		return
	}
	if j.retryTimer != nil {
		return
	}
	gen := j.generation
	j.retryTimer = time.AfterFunc(j.retryAfter.Sub(now), func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if !j.closed && j.generation == gen {
			j.retryTimer = nil
			m.enqueueLocked(j)
		}
	})
}
func (m *Manager) dequeueRemoveLocked(j *job) {
	if !j.queued {
		return
	}
	for i, queued := range m.queue {
		if queued == j {
			copy(m.queue[i:], m.queue[i+1:])
			m.queue[len(m.queue)-1] = nil
			m.queue = m.queue[:len(m.queue)-1]
			break
		}
	}
	j.queued = false
}
func (m *Manager) demandUnsatisfiedLocked(j *job, index int, d *demand) bool {
	if d == nil || d.count <= 0 || d.err != nil {
		return false
	}
	return index == -1 && j.init == nil || index >= 0 && !m.cache.has(j.id+"/"+strconv.Itoa(index))
}

// selectStartLocked picks the oldest unsatisfied segment demand, falling back
// to the initial segment only when init.mp4 is the sole unsatisfied demand.
func (m *Manager) selectStartLocked(j *job) int {
	start, order, initOnly := -1, ^uint64(0), false
	for index, d := range j.demands {
		if !m.demandUnsatisfiedLocked(j, index, d) {
			continue
		}
		if index == -1 {
			initOnly = true
		} else if d.order < order {
			order, start = d.order, index
		}
	}
	if start >= 0 {
		return start
	}
	if initOnly {
		return j.timeline.Segment(j.initial)
	}
	return -1
}

// demandWindowLocked classifies unsatisfied demands against the active run
// cursor and computes the justified exclusive lookahead horizon.
func (m *Manager) demandWindowLocked(j *job) (inWindow, outOfWindow bool, horizon int) {
	if j.runLastServed >= j.runStart {
		horizon = min(j.timeline.Len(), j.runLastServed+lookaheadSegments)
	}
	for index, d := range j.demands {
		if !m.demandUnsatisfiedLocked(j, index, d) {
			continue
		}
		if index == -1 {
			inWindow = true
			horizon = max(horizon, min(j.timeline.Len(), j.runStart+lookaheadSegments))
		} else if index >= j.runCursor && index < j.runCursor+lookaheadSegments {
			inWindow = true
			horizon = max(horizon, min(j.timeline.Len(), index+lookaheadSegments))
		} else {
			outOfWindow = true
		}
	}
	return inWindow, outOfWindow, horizon
}

func (m *Manager) hasUncachedInHorizonLocked(j *job, from, horizon int) bool {
	for i := from; i < horizon; i++ {
		if !m.cache.has(j.id + "/" + strconv.Itoa(i)) {
			return true
		}
	}
	return false
}

func (m *Manager) updateRunHorizonLocked(j *job) {
	inWindow, outOfWindow, desired := m.demandWindowLocked(j)
	grown := desired > j.runHorizon
	j.runHorizon = desired
	if grown {
		changed(j)
	}
	if !shouldPreempt(j, inWindow, outOfWindow, desired) {
		stopTimer(&j.preemptTimer)
		return
	}
	if j.waitingHorizon {
		changed(j)
		return
	}
	if m.deps.preemptDelay <= 0 {
		m.preemptRunLocked(j)
		return
	}
	if j.preemptTimer != nil {
		return
	}
	gen := j.generation
	j.preemptTimer = time.AfterFunc(m.deps.preemptDelay, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if j.closed || j.run == nil || j.generation != gen {
			return
		}
		j.preemptTimer = nil
		if in, out, h := m.demandWindowLocked(j); shouldPreempt(j, in, out, h) {
			m.preemptRunLocked(j)
		}
	})
}

func shouldPreempt(j *job, inWindow, outOfWindow bool, desired int) bool {
	if j.run == nil || j.closed || j.run.ctx.Err() != nil || inWindow {
		return false
	}
	return outOfWindow || (j.runLastServed < j.runStart && desired <= j.runCursor) ||
		(j.runNext >= 0 && j.runNext >= desired)
}

func (m *Manager) preemptRunLocked(j *job) {
	stopTimer(&j.preemptTimer)
	if j.run == nil || j.closed {
		return
	}
	j.generation++
	j.run.cancel(context.Canceled)
	changed(j)
}

func (m *Manager) onDemandRemovedLocked(j *job) {
	if j.closed {
		return
	}
	if j.queued && m.selectStartLocked(j) < 0 {
		m.dequeueRemoveLocked(j)
		if j.terminalFailure == "" && !j.preparing {
			j.state = "ready"
		}
		return
	}
	if j.run != nil {
		m.updateRunHorizonLocked(j)
	}
}

func (m *Manager) worker() {
	defer m.wg.Done()
	for {
		claim := m.claimNextRun()
		if claim == nil {
			return
		}
		m.runJob(claim)
	}
}

// claimNextRun pops the next queued job and transitions it directly to running
// under one lock acquisition so stop/end/preemption never observe a gap.
func (m *Manager) claimNextRun() *runClaim {
	for {
		m.mu.Lock()
		for len(m.queue) > 0 {
			j := m.queue[0]
			copy(m.queue, m.queue[1:])
			m.queue[len(m.queue)-1] = nil
			m.queue = m.queue[:len(m.queue)-1]
			j.queued = false
			if len(m.queue) > 0 {
				m.signalQueue()
			}
			if j.closed || !j.everPrepared || j.terminalFailure != "" || j.run != nil {
				continue
			}
			start := m.selectStartLocked(j)
			if start < 0 {
				j.state = "ready"
				continue
			}
			now := m.now()
			runCtx, runCancel := context.WithCancelCause(j.ctx)
			j.generation++
			claim := &runClaim{job: j, start: start, generation: j.generation, ctx: runCtx, cancel: runCancel, inputKey: token()}
			j.run, j.waitingHorizon = claim, false
			m.inputs[claim.inputKey] = claim
			j.runStart, j.runCursor, j.runNext, j.runLastServed = start, start, start, -1
			j.runHorizon = min(j.timeline.Len(), start+lookaheadSegments)
			j.state, j.failure, j.runs = "producing", "", j.runs+1
			j.requested = j.timeline.Cuts[start]
			j.runStartTicks = j.timeline.Cuts[max(0, start-1)]
			j.produced = j.runStartTicks
			j.runStarted, j.runActiveSince, j.runActiveDuration = now, now, 0
			stopTimer(&j.preemptTimer)
			stopTimer(&j.retryTimer)
			changed(j)
			m.mu.Unlock()
			return claim
		}
		closed := m.closed
		m.mu.Unlock()
		if closed {
			return nil
		}
		select {
		case <-m.ctx.Done():
			return nil
		case <-m.queueWake:
		}
	}
}

func (m *Manager) allowSegment(j *job, claim *runClaim, next int, stallTimer *time.Timer) error {
	if next < claim.start {
		return nil
	}
	var parkTimer *time.Timer
	defer func() { stopTimer(&parkTimer) }()
	for {
		m.mu.Lock()
		if j.closed || j.generation != claim.generation {
			m.mu.Unlock()
			return context.Canceled
		}
		if claim.ctx.Err() != nil {
			m.mu.Unlock()
			return context.Cause(claim.ctx)
		}
		j.runCursor = max(j.runCursor, next)
		j.produced = max(j.produced, j.timeline.Cuts[next])
		j.runNext = -1
		inWindow, outOfWindow, horizon := m.demandWindowLocked(j)
		j.runHorizon = horizon
		obsolete := !inWindow && (outOfWindow || j.runLastServed < j.runStart)
		yieldToPeer := len(m.queue) > 0 && (!inWindow || next > claim.start)
		if obsolete || yieldToPeer {
			m.mu.Unlock()
			return errWindowReady
		}
		if next < horizon && m.hasUncachedInHorizonLocked(j, next, horizon) {
			if j.waitingHorizon {
				j.waitingHorizon, j.runActiveSince = false, m.now()
			}
			j.runNext = next
			if claim.ctx.Err() == nil {
				stallTimer.Reset(m.cfg.WorkTimeout)
			}
			m.mu.Unlock()
			return nil
		}
		if (j.paused != nil && *j.paused && !inWindow) || m.deps.parkDelay <= 0 {
			m.mu.Unlock()
			return errWindowReady
		}
		if !j.waitingHorizon {
			stallTimer.Stop()
			if delta := m.now().Sub(j.runActiveSince); delta > 0 {
				j.runActiveDuration += delta
			}
			j.waitingHorizon = true
		}
		if parkTimer == nil {
			parkTimer = time.NewTimer(m.deps.parkDelay)
		}
		ch := j.changed
		m.mu.Unlock()
		select {
		case <-claim.ctx.Done():
			return context.Cause(claim.ctx)
		case <-parkTimer.C:
			return errWindowReady
		case <-ch:
		}
	}
}

func (m *Manager) runJob(claim *runClaim) {
	j := claim.job
	stallTimer := time.AfterFunc(m.cfg.WorkTimeout, func() { claim.cancel(context.DeadlineExceeded) })
	valid := func() bool { return !j.closed && j.generation == claim.generation }
	err := m.deps.run(claim.ctx, runSpec{
		Input: m.inputBase + claim.inputKey, Plan: j.plan, Timeline: j.timeline, Start: claim.start, End: j.timeline.Len(),
		Allow: func(next int) error { return m.allowSegment(j, claim, next, stallTimer) },
		Started: func(pid int) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if valid() {
				j.pid = pid
			}
		},
		Init: func(data []byte, tracks []movieTrack) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			if !valid() {
				return context.Canceled
			}
			if j.init == nil {
				j.init, j.tracks = append([]byte(nil), data...), tracks
				if d := j.demands[-1]; d != nil && d.count > 0 && d.err == nil && j.runLastServed < j.runStart {
					j.runLastServed = j.runStart
				}
				if claim.ctx.Err() == nil {
					stallTimer.Reset(m.cfg.WorkTimeout)
				}
				changed(j)
			} else if !sameTracks(j.tracks, tracks) {
				return errTrackMismatch
			}
			return nil
		},
		Writer: func(index int) (*cacheWriter, error) {
			key := j.id + "/" + strconv.Itoa(index)
			m.mu.Lock()
			ok, deduplicated := valid(), m.cache.has(key)
			m.mu.Unlock()
			if !ok {
				return nil, context.Canceled
			}
			if deduplicated {
				return nil, nil
			}
			// Beginning a writer touches the filesystem, so it stays outside m.mu.
			return m.cache.begin(key)
		},
		Commit: func(index int, w *cacheWriter) error {
			m.mu.Lock()
			ok := valid()
			m.mu.Unlock()
			if !ok {
				return context.Canceled
			}
			// The store rechecks the run's own context under its own lock right
			// before publishing. Every invalidation path (stop, preemption, end,
			// owner retirement) cancels that context, so a run canceled in
			// between cannot expose a segment. Reading it takes no m.mu, so the
			// gate cannot invert the manager and store lock order.
			if err := w.commit(func() bool { return claim.ctx.Err() == nil }); err != nil {
				return err
			}
			m.mu.Lock()
			stale := !valid()
			m.mu.Unlock()
			if stale {
				m.cache.dropPrefix(j.id + "/" + strconv.Itoa(index))
				return context.Canceled
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			j.produced, j.runCursor = max(j.produced, j.timeline.Cuts[index+1]), max(j.runCursor, index+1)
			if d := j.demands[index]; d != nil && d.count > 0 && d.err == nil && index > j.runLastServed {
				j.runLastServed = index
			}
			j.runNext, j.transientFailures, j.failure, j.retryAfter = -1, 0, "", time.Time{}
			if claim.ctx.Err() == nil {
				stallTimer.Reset(m.cfg.WorkTimeout)
			}
			changed(j)
			return nil
		},
	})
	stallTimer.Stop()
	if errors.Is(err, errWindowReady) {
		err = nil
	} else if claim.ctx.Err() != nil {
		if errors.Is(context.Cause(claim.ctx), context.DeadlineExceeded) {
			err = context.DeadlineExceeded
		} else {
			err = context.Canceled
		}
	}
	claim.cancel(nil)

	m.mu.Lock()
	runReach := max(j.runHorizon, j.runCursor+1)
	stopTimer(&j.preemptTimer)
	m.mu.Unlock()
	claim.inputHandlers.Wait()

	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.inputs, claim.inputKey)
	j.run, j.waitingHorizon, j.runNext, j.pid = nil, false, -1, 0
	if j.closed {
		return
	}
	if j.generation != claim.generation || err == nil || errors.Is(err, context.Canceled) {
		j.state = "ready"
	} else {
		m.recordFailureLocked(j, err)
		if j.terminalFailure == "" {
			for idx, d := range j.demands {
				if idx == -1 || (idx >= claim.start && idx < runReach) {
					d.err = err
					delete(j.demands, idx)
				}
			}
		}
	}
	changed(j)
	m.scheduleLocked(j)
}
