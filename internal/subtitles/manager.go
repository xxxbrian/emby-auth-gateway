package subtitles

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/blobstore"
)

const (
	maxJobs         = 64
	maxTracks       = 64
	maxGrants       = 2048
	leaseLifetime   = 2 * time.Minute
	previewLifetime = time.Minute
	probeLifetime   = 5 * time.Minute
	retryDelay      = 30 * time.Second
)

// trackPhase is the persisted-state machine of one track. Reason codes remain
// strings because they are the admin vocabulary.
type trackPhase string

const (
	phaseUnknown     trackPhase = "unknown"
	phaseProbing     trackPhase = "probing"
	phaseReady       trackPhase = "ready"
	phaseUnavailable trackPhase = "unavailable"
)

// Reason codes for a track that cannot be offered.
const (
	reasonUpstreamDown    = "upstream_unavailable"
	reasonUnsupported     = "unsupported"
	reasonInvalidSubtitle = "invalid_subtitle"
	reasonCacheUnusable   = "cache_capacity_or_storage"
	reasonViewerLeft      = "no_web_viewers"
	reasonSourceChanged   = "source_changed"
	reasonStopped         = "canceled_or_timeout"
)

type trackState struct {
	track            Track
	state            trackPhase
	reason, artifact string
	format           string
	cues             int
	bytes            int64
	checked          time.Time
	// demand marks a fresh selection or a newly seen track. It outranks the
	// retry backoff so a selection made during an in-flight fetch is retried by
	// the follow-up instead of waiting out a failure it did not cause.
	demand bool
}

type viewer struct {
	input    Input
	touched  time.Time
	selected *int
	playback bool
	// probe records that this admission asked the manager to work, so a
	// ready-only projection does not become a priority source.
	probe bool
	// passive marks a ready-only projection: it may read finished artifacts but
	// never supplies worker input or keeps preparation alive.
	passive bool
}

type job struct {
	key, id, itemID, sourceID, name string
	size                            int64
	created, updated                time.Time
	tracks                          map[int]*trackState
	viewers                         map[string]*viewer
	cancel                          context.CancelFunc
	running                         bool
	// dirty marks work a run has not observed: a new track, or a track a viewer
	// selected after the run projected its priority list.
	dirty   bool
	changed chan struct{}
}

type grant struct {
	id, owner, playback, item, jobKey string
	index                             int
	artifact, format                  string
	input                             Input
	last                              time.Time
}

type Manager struct {
	mu        sync.Mutex
	cfg       Config
	ctx       context.Context
	cancel    context.CancelFunc
	closed    bool
	closeOnce sync.Once
	closeErr  error
	wg        sync.WaitGroup
	jobs      map[string]*job
	grants    map[string]*grant
	store     *blobstore.Store
	active    int
	// queue holds jobs that want a worker, in admission order. A released
	// worker starts the head without waiting for another Prepare.
	queue []*job
}

func New(cfg Config) (*Manager, error) {
	if cfg.CacheBytes == 0 {
		cfg.CacheBytes = 128 << 20
	}
	if cfg.Workers == 0 {
		cfg.Workers = 1
	}
	if cfg.PrepareTimeout == 0 {
		cfg.PrepareTimeout = 2 * time.Second
	}
	if cfg.WorkTimeout == 0 {
		cfg.WorkTimeout = 30 * time.Second
	}
	if cfg.CacheBytes < 1 || cfg.Workers < 1 || cfg.Workers > 4 || cfg.PrepareTimeout < 0 || cfg.PrepareTimeout > 5*time.Second || cfg.WorkTimeout < 0 || cfg.WorkTimeout > 2*time.Minute {
		return nil, fmt.Errorf("invalid subtitle resource limits")
	}
	if cfg.BootID == "" {
		var err error
		cfg.BootID, err = randomID()
		if err != nil {
			return nil, err
		}
	}
	s, err := openStore(cfg.Dir, cfg.CacheBytes)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{cfg: cfg, ctx: ctx, cancel: cancel, jobs: map[string]*job{}, grants: map[string]*grant{}, store: s}
	m.wg.Add(1)
	go m.maintain()
	return m, nil
}

func randomID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func viewerKey(owner, playback string) string { return hash(owner, playback) }

// validShape checks the request's structure without asking for authorization.
func validShape(ctx context.Context, in Input) bool {
	return ctx.Err() == nil && in.Owner != "" && in.PlaybackID != "" && in.ItemID != "" && in.SourceID != "" && in.SourceKey != "" && len(in.SourceKey) <= 2048 && len(in.Tracks) <= maxTracks
}

func validInput(ctx context.Context, in Input) bool {
	return validShape(ctx, in) && in.Valid != nil && in.Valid(ctx)
}

// admission returns the single decisive check for one projection. A supplied
// authority replaces the input's own scoped check; the input must still carry
// a fresh callback because workers and delivery revalidate independently of
// this decision.
func admission(in Input, selection Selection) func(context.Context) bool {
	switch {
	case in.Valid == nil:
		return nil
	case selection.Authority != nil && selection.Authority.Valid != nil:
		return selection.Authority.Valid
	default:
		return in.Valid
	}
}

// Prepare projects only artifacts already ready at return. Bounded preparation
// may continue for actual Web subscribers; catalog calls with Probe=false do
// no upstream work. An unavailable subtitle never fails a playback response.
func (m *Manager) Prepare(ctx context.Context, in Input, selection Selection) []Ready {
	if m == nil {
		return nil
	}
	// Validate structure once, then take one admission decision: the
	// projection's own authority when supplied, otherwise the input's checks.
	// The same decision admits work and projects it, and it is asked once more
	// after any wait so a revocation during the wait is honored.
	valid := admission(in, selection)
	if !validShape(ctx, in) || valid == nil || !valid(ctx) {
		return nil
	}
	in.Tracks = append([]Track(nil), in.Tracks...)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	key := hash(in.SourceKey, in.SourceID)
	j := m.jobs[key]
	if j == nil {
		if !selection.Probe || len(m.jobs) >= maxJobs {
			m.mu.Unlock()
			return nil
		}
		id, err := randomID()
		if err != nil {
			m.mu.Unlock()
			return nil
		}
		now := time.Now()
		j = &job{key: key, id: id, itemID: safeLabel(in.ItemID), sourceID: safeLabel(in.SourceID), name: safeLabel(in.SourceName), size: in.Size, created: now, updated: now, tracks: map[int]*trackState{}, viewers: map[string]*viewer{}, changed: make(chan struct{})}
		m.jobs[key] = j
	}
	now := time.Now()
	// A ready-only projection must not create work: an unseen track stays
	// unknown until a probing request asks for it.
	for _, t := range in.Tracks {
		if t.Index < 0 || t.Index > 1024 || j.tracks[t.Index] != nil {
			continue
		}
		if !selection.Probe || len(j.tracks) >= maxTracks {
			continue
		}
		j.tracks[t.Index] = &trackState{track: t, state: phaseUnknown}
		j.dirty = true
	}
	vk := viewerKey(in.Owner, in.PlaybackID)
	if len(j.viewers) >= maxGrants && j.viewers[vk] == nil {
		m.mu.Unlock()
		return nil
	}
	var selected *int
	if selection.Index != nil {
		index := *selection.Index
		selected = &index
	}
	existing := j.viewers[vk]
	previous := existing
	var current *viewer
	// A ready-only projection never owns preparation and never displaces an
	// admission that does. It reuses the existing owner's input so a projection
	// cannot downgrade the lease the worker is preparing under.
	if !selection.Probe && !selection.Playback && existing != nil && !existing.passive {
		current = existing
	} else {
		current = &viewer{input: in, touched: now, selected: selected, playback: selection.Playback, probe: selection.Probe}
		current.passive = !selection.Probe && !current.playback
		if existing != nil && existing.playback && !selection.Playback {
			// Browsing the same item must not demote an active Web playback lease.
			current.playback, current.probe, current.selected = true, existing.probe || selection.Probe, existing.selected
		}
		// Each call gets a distinct admission pointer, so cancellation of an
		// older request cannot detach a newer request using this same
		// viewer/source.
		j.viewers[vk] = current
	}
	if selection.Playback {
		m.adoptPreviewsLocked(j, vk, in, existing != nil && !existing.playback)
	}
	if selected != nil && *selected >= 0 && selection.Probe {
		// A different selection is fresh demand and retries now; repeating it
		// is a poll and keeps the retry delay.
		chosen := -1
		if existing != nil && existing.selected != nil {
			chosen = *existing.selected
		}
		if t := j.tracks[*selected]; chosen != *selected && t != nil && t.state != phaseReady {
			j.dirty = true
			t.demand = true
			t.checked = time.Time{}
		}
	}
	if selection.Probe {
		m.enqueueLocked(j)
	}
	wait := j.changed
	shouldWait := selection.Probe && j.running
	m.mu.Unlock()
	if shouldWait {
		timer := time.NewTimer(m.cfg.PrepareTimeout)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				m.cancelPrepare(ctx.Err(), j, vk, current, previous)
				return nil
			case <-timer.C:
				goto ready
			case <-wait:
			}
			m.mu.Lock()
			// A selected ready result can return immediately. Otherwise wait
			// until the bounded job or prepare deadline completes.
			done := !j.running
			if selected != nil {
				if t := j.tracks[*selected]; t != nil && t.state == phaseReady {
					done = true
				}
			}
			wait = j.changed
			m.mu.Unlock()
			if done {
				break
			}
		}
	}
ready:
	// Only a projection that actually waited re-asks the admission decision, so
	// a revocation during the wait is honored. A warm no-wait projection takes
	// the decision it already made. Workers and delivery keep their own checks.
	if ctx.Err() != nil || shouldWait && !valid(ctx) {
		m.cancelPrepare(ctx.Err(), j, vk, current, previous)
		return nil
	}
	return m.project(ctx, j, vk, in, selection.Authority)
}

// project authorizes only the tracks ready enough to appear. Prepare already
// took this call's admission decision; each ready track still gets its own
// delivery-path decision.
func (m *Manager) project(ctx context.Context, j *job, vk string, in Input, authority *Authority) []Ready {
	m.mu.Lock()
	if m.closed || j.viewers[vk] == nil {
		m.mu.Unlock()
		return nil
	}
	ready := make([]int, 0, len(in.Tracks))
	for _, track := range in.Tracks {
		if t := j.tracks[track.Index]; t != nil && t.state == phaseReady {
			ready = append(ready, track.Index)
		}
	}
	m.mu.Unlock()
	// The input's own delivery check is decisive, and a scoped callback may only
	// narrow it. An authority that carries no track callback therefore cannot
	// widen access, and one that allows cannot overturn the input's denial.
	var scoped func(context.Context, Track) bool
	if authority != nil {
		scoped = authority.ValidTrack
	}
	allowed := make(map[int]bool, len(ready))
	for _, index := range ready {
		// A track the projection does not carry has no policy decision to make.
		position := indexPosition(in.Tracks, index)
		if position < 0 {
			continue
		}
		track := in.Tracks[position]
		if in.ValidTrack != nil && !in.ValidTrack(ctx, track) {
			continue
		}
		if scoped != nil && !scoped(ctx, track) {
			continue
		}
		allowed[index] = true
	}
	if ctx.Err() != nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || j.viewers[vk] == nil {
		return nil
	}
	return m.readyLocked(j, in, allowed)
}

// indexPosition locates a stream index in the input's track list; -1 means the
// projection does not carry it, so no policy decision can be attributed to it.
func indexPosition(tracks []Track, index int) int {
	for i, track := range tracks {
		if track.Index == index {
			return i
		}
	}
	return -1
}

// Once actual playback owns this source, its earlier detail/negotiation
// previews are no longer independent reasons to keep optional work alive.
// Existing preview URLs follow the actual playback, while other sources,
// items, and viewers keep their own leases.
func (m *Manager) adoptPreviewsLocked(j *job, actualKey string, in Input, retired bool) {
	for key, v := range j.viewers {
		if key == actualKey || v.playback || v.input.Owner != in.Owner || v.input.ItemID != in.ItemID {
			continue
		}
		delete(j.viewers, key)
		retired = true
		for _, g := range m.grants {
			if g.jobKey == j.key && g.owner == in.Owner && g.item == in.ItemID && g.playback == v.input.PlaybackID {
				g.playback, g.input, g.last = in.PlaybackID, in, time.Now()
			}
		}
	}
	if !retired || j.cancel == nil {
		return
	}
	// Explicit Off must not inherit preview-only work. Another owner with an
	// explicit track selection needs the run finished, and a peer already
	// admitted with Probe=true keeps its ordinary document probes alive even
	// without a selection. A ready-only projection is not an owner, and the
	// adopting playback is never its own peer: the gateway negotiates
	// PlaybackInfo with Probe=true, so counting it would always keep the retired
	// preview alive.
	for key, v := range j.viewers {
		if key == actualKey || v.passive {
			continue
		}
		if selectedInput(v) || v.probe {
			return
		}
	}
	j.cancel()
}

// retirePassiveLocked releases the ready-only projection this stop belongs to,
// so a passive entry cannot outlive its own playback. Other viewers keep their
// own leases; abandoned ones expire through maintenance.
func (m *Manager) retirePassiveLocked(j *job, owner, playbackID string) {
	key := viewerKey(owner, playbackID)
	v := j.viewers[key]
	if v == nil || !v.passive {
		return
	}
	delete(j.viewers, key)
}

// releaseLocked retires one viewer's admissions on a job and settles what that
// leaves behind. Other owners and ready-only leases keep the job alive; the last
// owner leaving converts only unfinished work to a cancellation, so completed
// results and established failures keep their own state.
func (m *Manager) releaseLocked(j *job, owner, playbackID string) {
	m.retirePassiveLocked(j, owner, playbackID)
	if hasAdmissionLocked(j) {
		return
	}
	for _, t := range j.tracks {
		if t.state == phaseReady || t.state != phaseUnknown && t.state != phaseProbing {
			continue
		}
		t.state, t.reason, t.checked, t.demand = phaseUnavailable, reasonViewerLeft, time.Now(), false
	}
	m.signalLocked(j)
	if j.cancel != nil {
		j.cancel()
	}
	// A job that is only waiting has no run to cancel, so it must leave the
	// queue explicitly or it would outlive the request that created it.
	m.pruneLocked()
}

// cancelPrepare detaches a request whose shared preparation budget expired. It
// uses the same ownership-aware release as a stop, so a queued or running entry
// cannot outlive the request that asked for it. A request that replaced an
// existing admission for the same viewer restores that admission instead, since
// its lease belongs to the earlier request.
func (m *Manager) cancelPrepare(err error, j *job, key string, current, previous *viewer) {
	if err != nil && !errors.Is(err, context.Canceled) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if j.viewers[key] != current {
		return
	}
	// A request that replaced a real preparation owner restores that owner,
	// whose lease belongs to the earlier request. Otherwise this projection's own
	// admission is retired so a disconnected request leaves no entry behind.
	if previous != nil && !previous.passive {
		j.viewers[key] = previous
		return
	}
	delete(j.viewers, key)
	m.releaseLocked(j, current.input.Owner, current.input.PlaybackID)
}

func (m *Manager) readyLocked(j *job, in Input, allowed map[int]bool) []Ready {
	var ready []Ready
	for _, track := range in.Tracks {
		if !allowed[track.Index] {
			continue
		}
		t := j.tracks[track.Index]
		if t == nil || t.state != phaseReady {
			continue
		}
		var g *grant
		for _, existing := range m.grants {
			if existing.owner == in.Owner && existing.playback == in.PlaybackID && existing.item == in.ItemID && existing.jobKey == j.key && existing.index == track.Index && existing.artifact == t.artifact {
				g = existing
				break
			}
		}
		if g == nil {
			if len(m.grants) >= maxGrants {
				continue
			}
			id, err := randomID()
			if err != nil {
				continue
			}
			if !m.store.Pin(t.artifact) {
				t.state, t.reason, t.checked = phaseUnavailable, reasonCacheUnusable, time.Now()
				m.signalLocked(j)
				continue
			}
			g = &grant{id: id, owner: in.Owner, playback: in.PlaybackID, item: in.ItemID, jobKey: j.key, index: track.Index, artifact: t.artifact, format: t.format, input: in, last: time.Now()}
			m.grants[id] = g
		} else {
			if !m.store.Has(t.artifact) {
				t.state, t.reason, t.checked = phaseUnavailable, reasonCacheUnusable, time.Now()
				m.signalLocked(j)
				continue
			}
			g.input = in
			g.last = time.Now()
		}
		ready = append(ready, Ready{Index: track.Index, ID: g.id, Format: g.format})
	}
	return ready
}

func (m *Manager) signalLocked(j *job) {
	close(j.changed)
	j.changed = make(chan struct{})
	j.updated = time.Now()
}

// enqueueLocked records that j wants a worker and starts one if capacity is
// free. A job stays queued only while every worker is busy, so releasing one
// run always admits the oldest waiting job.
func (m *Manager) enqueueLocked(j *job) {
	if j.running || !m.wantsWorkLocked(j) {
		return
	}
	for _, queued := range m.queue {
		if queued == j {
			return
		}
	}
	m.queue = append(m.queue, j)
	m.dispatchLocked()
}

func (m *Manager) dispatchLocked() {
	m.pruneLocked()
	for m.active < m.cfg.Workers && len(m.queue) > 0 {
		j := m.queue[0]
		m.queue = m.queue[1:]
		// A job with no admission left, or one the manager has closed, must
		// not hold a worker or stay in the queue.
		if m.closed || j.running || !hasAdmissionLocked(j) || !m.wantsWorkLocked(j) {
			continue
		}
		ctx, cancel := context.WithTimeout(m.ctx, m.cfg.WorkTimeout)
		j.cancel = cancel
		j.running = true
		j.dirty = false
		m.active++
		m.wg.Add(1)
		go m.run(ctx, j)
	}
}

// wantsWorkLocked reports whether any track still needs a bounded attempt.
func (m *Manager) wantsWorkLocked(j *job) bool {
	for _, t := range j.tracks {
		if t.phaseWantsProbe() {
			return true
		}
	}
	return false
}

// phaseWantsProbe is the shared retry policy: unknown always wants work, a
// failure waits out the retry delay, and a ready result re-probes after its
// lifetime.
func (t *trackState) phaseWantsProbe() bool {
	if t.state == phaseUnknown || t.demand {
		return true
	}
	if t.state != phaseReady {
		return time.Since(t.checked) >= retryDelay
	}
	return time.Since(t.checked) >= probeLifetime
}

// hasAdmissionLocked reports whether any viewer owns preparation. A ready-only
// projection is not an admission, so it never keeps a run alive.
func hasAdmissionLocked(j *job) bool {
	for _, v := range j.viewers {
		if !v.passive {
			return true
		}
	}
	return false
}

// pruneLocked drops queued jobs with no admission. It also runs before every
// dispatch, so a request that returned while its entry waited is still released
// as soon as the worker that blocked it moves on.
func (m *Manager) pruneLocked() {
	kept := m.queue[:0]
	for _, j := range m.queue {
		if hasAdmissionLocked(j) {
			kept = append(kept, j)
			continue
		}
		j.dirty = false
	}
	m.queue = kept
}

func (m *Manager) run(ctx context.Context, j *job) {
	defer m.wg.Done()
	defer func() {
		m.mu.Lock()
		j.running = false
		j.cancel()
		j.cancel = nil
		m.active--
		// A new track or a later selection arrived while this pass held the
		// worker; the job re-enters behind jobs that have already waited.
		if j.dirty && hasAdmissionLocked(j) && m.wantsWorkLocked(j) {
			j.dirty = false
			m.queue = append(m.queue, j)
		}
		m.signalLocked(j)
		m.dispatchLocked()
		m.mu.Unlock()
	}()
	m.mu.Lock()
	indices := make([]int, 0, len(j.tracks))
	for index := range j.tracks {
		indices = append(indices, index)
	}
	priority := func(index int) int {
		if _, selected := m.inputLocked(j, index, true); selected {
			return 0
		}
		t := j.tracks[index].track
		if t.External {
			return 1
		}
		if strings.EqualFold(t.Codec, "ass") || strings.EqualFold(t.Codec, "ssa") {
			return 2
		}
		return 3
	}
	sort.Slice(indices, func(i, k int) bool {
		a, b := priority(indices[i]), priority(indices[k])
		if a != b {
			return a < b
		}
		return indices[i] < indices[k]
	})
	m.mu.Unlock()
	probes := 0
	for _, index := range indices {
		if ctx.Err() != nil {
			return
		}
		m.mu.Lock()
		t := j.tracks[index]
		// A track without an owning admission that carries it is skipped, not
		// fatal for the pass: a later track may still belong to another owner.
		in, ok := m.inputLocked(j, index, false)
		if !ok {
			m.mu.Unlock()
			continue
		}
		probe := t.demand || t.state == phaseUnknown || t.state != phaseReady && time.Since(t.checked) >= retryDelay || t.state == phaseReady && time.Since(t.checked) >= probeLifetime
		// A selection that arrived before this attempt is consumed by it; one
		// that arrives during the fetch leaves demand set for the follow-up.
		demanded := t.demand
		t.demand = false
		if probe {
			t.state = phaseProbing
			t.reason = ""
			m.signalLocked(j)
		}
		m.mu.Unlock()
		if !probe {
			continue
		}
		if probes >= 4 {
			m.mu.Lock()
			t.state = phaseUnknown
			m.mu.Unlock()
			continue
		}
		if !textCodec(t.track.Codec) || in.Fetch == nil {
			m.failed(j, t, "unsupported")
			continue
		}
		fetchCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		probes++
		var data []byte
		var format string
		var err error
		if in.Valid(fetchCtx) {
			data, format, err = in.Fetch(fetchCtx, t.track)
		} else {
			err = ErrUnavailable
		}
		cancel()
		m.mu.Lock()
		late := t.demand && demanded
		m.mu.Unlock()
		if err != nil {
			// A selection that arrived during this fetch is still owed its own
			// attempt, so the follow-up retries instead of waiting out the
			// backoff this failure would otherwise start.
			if late {
				m.failedDemanded(j, t, "upstream_unavailable")
			} else {
				m.failed(j, t, "upstream_unavailable")
			}
			continue
		}
		if len(data) == 0 {
			m.failed(j, t, "upstream_empty")
			continue
		}
		data, format, cues, err := normalizeText(data, format)
		if err != nil {
			reason := "invalid_subtitle"
			if errors.Is(err, errEmptyDocument) {
				reason = "upstream_empty"
			}
			m.failed(j, t, reason)
			continue
		}
		key := hash("upstream-v1", m.cfg.BootID, in.SourceKey, strconv.Itoa(index), t.track.Codec, hash(string(data)))
		m.publish(ctx, j, t, key, data, format, cues)
	}
}

// selectedInput reports the input of an admitted viewer that explicitly chose a
// track. A ready-only projection (Probe:false, Playback:false) must not reorder
// or widen worker priority.
func selectedInput(v *viewer) bool {
	return (v.playback || v.probe) && v.selected != nil && *v.selected >= 0
}

// inputLocked resolves the input a worker may fetch one track with. Only a
// viewer that owns preparation qualifies, and its input must actually advertise
// the track; a ready-only projection never supplies worker input. A selected
// track is preferred, then any owning admission that carries the index.
func (m *Manager) inputLocked(j *job, index int, selectedOnly bool) (Input, bool) {
	var fallback *Input
	for _, v := range j.viewers {
		if v.passive || v.input.Valid == nil || !hasTrack(v.input, index) {
			continue
		}
		if selectedInput(v) && *v.selected == index {
			return v.input, true
		}
		if !selectedOnly && fallback == nil {
			input := v.input
			fallback = &input
		}
	}
	if fallback == nil {
		return Input{}, false
	}
	return *fallback, true
}

// hasTrack reports whether the input advertises a subtitle stream index.
func hasTrack(in Input, index int) bool {
	for _, track := range in.Tracks {
		if track.Index == index {
			return true
		}
	}
	return false
}

// failedDemanded records a retryable failure for a track a viewer had just
// selected, leaving it eligible for the immediate follow-up attempt.
func (m *Manager) failedDemanded(j *job, t *trackState, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.state, t.reason, t.checked, t.demand = phaseUnavailable, reason, time.Time{}, true
	m.signalLocked(j)
}

func (m *Manager) failed(j *job, t *trackState, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.state = phaseUnavailable
	t.reason = reason
	t.checked = time.Now()
	m.signalLocked(j)
}

func (m *Manager) publish(ctx context.Context, j *job, t *trackState, key string, data []byte, format string, cues int) {
	m.mu.Lock()
	canceled := m.closed || ctx.Err() != nil || len(j.viewers) == 0
	m.mu.Unlock()
	var putErr error
	if !canceled {
		m.store.Protect(key, 1)
		defer m.store.Protect(key, -1)
		putErr = m.store.Put(key, data)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if canceled || m.closed || ctx.Err() != nil || len(j.viewers) == 0 {
		t.state = phaseUnavailable
		t.reason = reasonStopped
		t.checked = time.Now()
		m.signalLocked(j)
		return
	}
	if putErr != nil {
		t.state = phaseUnavailable
		t.reason = reasonCacheUnusable
	} else {
		t.state = phaseReady
		t.reason = ""
		t.artifact = key
		t.format = format
		t.cues = cues
		t.bytes = int64(len(data))
	}
	t.checked = time.Now()
	m.signalLocked(j)
}

// Open authenticates the scoped grant again and returns a pinned seekable file.
// Callers must Close the returned reader.
func (m *Manager) Open(ctx context.Context, owner, itemID, grantID string) (io.ReadSeekCloser, string, error) {
	if m == nil {
		return nil, "", ErrUnavailable
	}
	m.mu.Lock()
	g := m.grants[grantID]
	if m.closed || g == nil || g.owner != owner || g.item != itemID || time.Since(g.last) > leaseLifetime {
		m.mu.Unlock()
		return nil, "", ErrUnavailable
	}
	copy := *g
	m.mu.Unlock()
	if !validInput(ctx, copy.input) {
		return nil, "", ErrUnavailable
	}
	if copy.input.ValidTrack != nil {
		allowed := false
		for _, track := range copy.input.Tracks {
			if track.Index == copy.index {
				allowed = copy.input.ValidTrack(ctx, track)
				break
			}
		}
		if !allowed {
			return nil, "", ErrUnavailable
		}
	}
	m.mu.Lock()
	if m.closed || m.grants[grantID] != g {
		m.mu.Unlock()
		return nil, "", ErrUnavailable
	}
	artifact, format := g.artifact, g.format
	g.last = time.Now()
	m.mu.Unlock()
	lease, err := m.store.Open(artifact)
	if err != nil {
		return nil, "", ErrUnavailable
	}
	return lease, format, nil
}

func (m *Manager) End(owner, playbackID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.endLocked(owner, playbackID)
}
func (m *Manager) endLocked(owner, playbackID string) {
	for _, j := range m.jobs {
		key := viewerKey(owner, playbackID)
		if j.viewers[key] == nil {
			continue
		}
		delete(j.viewers, key)
		m.releaseLocked(j, owner, playbackID)
	}
	m.pruneLocked()
	for id, g := range m.grants {
		if g.owner == owner && g.playback == playbackID {
			m.store.Protect(g.artifact, -1)
			delete(m.grants, id)
		}
	}
}

func (m *Manager) Touch(owner, playbackID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for _, j := range m.jobs {
		if v := j.viewers[viewerKey(owner, playbackID)]; v != nil {
			v.touched = now
		}
	}
	for _, g := range m.grants {
		if g.owner == owner && g.playback == playbackID {
			g.last = now
		}
	}
}

func (m *Manager) MovePlayback(owner, oldID, newID string) {
	if m == nil || oldID == newID || newID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		oldKey := viewerKey(owner, oldID)
		if v := j.viewers[oldKey]; v != nil {
			delete(j.viewers, oldKey)
			newKey := viewerKey(owner, newID)
			if current := j.viewers[newKey]; current != nil {
				// The destination is the newly negotiated playback. Its input
				// and subtitle choice supersede the old playback's selection.
				// Merge the lease without restoring an old language or Off state.
				current.playback = current.playback || v.playback
				if v.touched.After(current.touched) {
					current.touched = v.touched
				}
			} else {
				v.input.PlaybackID = newID
				j.viewers[newKey] = v
			}
		}
	}
	for _, g := range m.grants {
		if g.owner == owner && g.playback == oldID {
			g.playback = newID
			g.input.PlaybackID = newID
			if j := m.jobs[g.jobKey]; j != nil {
				if current := j.viewers[viewerKey(owner, newID)]; current != nil && current.input.ItemID == g.item {
					g.input = current.input
				}
			}
		}
	}
}

func (m *Manager) maintain() {
	defer m.wg.Done()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case now := <-ticker.C:
			m.mu.Lock()
			for _, j := range m.jobs {
				for _, v := range j.viewers {
					lifetime := previewLifetime
					if v.playback {
						lifetime = leaseLifetime
					}
					if now.Sub(v.touched) > lifetime {
						m.endLocked(v.input.Owner, v.input.PlaybackID)
					}
				}
			}
			for key, j := range m.jobs {
				if !j.running && len(j.viewers) == 0 && now.Sub(j.updated) > probeLifetime {
					delete(m.jobs, key)
				}
			}
			m.mu.Unlock()
		}
	}
}

func (m *Manager) HasActiveWork() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active > 0
}

func (m *Manager) Snapshot() Snapshot {
	if m == nil {
		return Snapshot{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := Snapshot{Enabled: !m.closed, BootID: m.cfg.BootID, Workers: m.cfg.Workers, Active: m.active, CacheBytes: m.store.Stats().Used, CacheBudget: m.cfg.CacheBytes, Grants: len(m.grants), Jobs: []JobView{}}
	queued := make(map[*job]bool, len(m.queue))
	for _, j := range m.queue {
		queued[j] = true
	}
	for _, j := range m.jobs {
		v := JobView{ID: j.id, ItemID: j.itemID, SourceID: j.sourceID, SourceName: j.name, SourceSize: j.size, State: "idle", CreatedAt: j.created, UpdatedAt: j.updated, Viewers: len(j.viewers), Tracks: []TrackView{}}
		if j.running {
			v.State = "preparing"
		} else if queued[j] {
			// A job refused for worker capacity is waiting, not idle.
			v.State = "queued"
		}
		for _, t := range j.tracks {
			// One readiness rule for totals, rows and details: a ready phase
			// whose artifact the cache no longer holds is not prepared. Request
			// policy is not an input; this describes the local cache only.
			state, reason, size := t.state, t.reason, int64(0)
			if t.artifact != "" && m.store.Has(t.artifact) {
				size = t.bytes
			} else if state == phaseReady {
				state, reason = phaseUnavailable, reasonCacheUnusable
			}
			if state == phaseReady {
				s.ReadyTracks++
			} else {
				s.PendingTracks++
			}
			v.Tracks = append(v.Tracks, TrackView{Index: t.track.Index, Language: safeLabel(t.track.Language), Name: safeLabel(t.track.Name), State: string(state), Format: t.format, Bytes: size, Cues: t.cues, Reason: reason})
		}
		sort.Slice(v.Tracks, func(i, k int) bool { return v.Tracks[i].Index < v.Tracks[k].Index })
		s.Jobs = append(s.Jobs, v)
	}
	sort.Slice(s.Jobs, func(i, j int) bool { return s.Jobs[i].CreatedAt.After(s.Jobs[j].CreatedAt) })
	return s
}

func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.closed = true
		m.cancel()
		m.mu.Unlock()
		m.wg.Wait()
		m.closeErr = m.store.Close()
	})
	return m.closeErr
}
