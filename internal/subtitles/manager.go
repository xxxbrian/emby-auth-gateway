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

type trackState struct {
	track                   Track
	state, reason, artifact string
	format                  string
	cues                    int
	bytes                   int64
	checked                 time.Time
}

type viewer struct {
	input    Input
	touched  time.Time
	selected *int
	playback bool
	// probe records that this admission asked the manager to work, so a
	// ready-only projection does not become a priority source.
	probe bool
}

type job struct {
	key, id, itemID, sourceID, name string
	size                            int64
	created, updated                time.Time
	tracks                          map[int]*trackState
	viewers                         map[string]*viewer
	cancel                          context.CancelFunc
	running                         bool
	changed                         chan struct{}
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

func validInput(ctx context.Context, in Input) bool {
	return ctx.Err() == nil && in.Owner != "" && in.PlaybackID != "" && in.ItemID != "" && in.SourceID != "" && in.SourceKey != "" && len(in.SourceKey) <= 2048 && len(in.Tracks) <= maxTracks && in.Valid != nil && in.Valid(ctx)
}

// Prepare projects only artifacts already ready at return. Bounded preparation
// may continue for actual Web subscribers; catalog calls with Probe=false do
// no upstream work. An unavailable subtitle never fails a playback response.
func (m *Manager) Prepare(ctx context.Context, in Input, selection Selection) []Ready {
	if m == nil || !validInput(ctx, in) {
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
	for _, t := range in.Tracks {
		if t.Index >= 0 && t.Index <= 1024 && j.tracks[t.Index] == nil && len(j.tracks) < maxTracks {
			j.tracks[t.Index] = &trackState{track: t, state: "unknown"}
		}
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
	created := existing == nil
	admission := &viewer{input: in, touched: now, selected: selected, playback: selection.Playback, probe: selection.Probe}
	if existing != nil && existing.playback && !selection.Playback {
		// Browsing the same item must not demote an active Web playback lease.
		admission.playback, admission.probe, admission.selected = true, existing.probe || selection.Probe, existing.selected
	}
	// Each call gets a distinct admission pointer, so cancellation of an older
	// request cannot detach a newer request using this same viewer/source.
	j.viewers[vk] = admission
	if selection.Playback {
		m.adoptPreviewsLocked(j, vk, in, existing != nil && !existing.playback)
	}
	if selection.Probe && !j.running {
		m.startLocked(j)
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
				m.cancelPrepare(ctx.Err(), j, vk, admission, created)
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
				if t := j.tracks[*selected]; t != nil && t.state == "ready" {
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
	if !validInput(ctx, in) {
		m.cancelPrepare(ctx.Err(), j, vk, admission, created)
		return nil
	}
	allowed := make(map[int]bool, len(in.Tracks))
	for _, track := range in.Tracks {
		allowed[track.Index] = in.ValidTrack == nil || in.ValidTrack(ctx, track)
	}
	if err := ctx.Err(); err != nil {
		m.cancelPrepare(err, j, vk, admission, created)
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || j.viewers[vk] == nil {
		return nil
	}
	return m.readyLocked(j, in, allowed)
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
	// Explicit Off must not inherit preview-only work. Another viewer's active
	// selection remains a valid reason to finish shared preparation, but a
	// ready-only projection is not a work owner.
	for _, v := range j.viewers {
		if selectedInput(v) {
			return
		}
	}
	j.cancel()
}

// A shared PlaybackInfo deadline can expire while preparing one source after
// another source's grants have already been advertised. It is a preparation
// budget, not a playback stop. Only explicit End releases playback-wide leases.
// A disconnected request may detach its own still-unclaimed, newly-created
// source admission; existing admissions and newer requests remain untouched.
func (m *Manager) cancelPrepare(err error, j *job, key string, admission *viewer, created bool) {
	if !errors.Is(err, context.Canceled) || !created {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if j.viewers[key] != admission {
		return
	}
	for _, g := range m.grants {
		if g.jobKey == j.key && g.owner == admission.input.Owner && g.playback == admission.input.PlaybackID {
			return
		}
	}
	delete(j.viewers, key)
	if len(j.viewers) == 0 && j.cancel != nil {
		j.cancel()
	}
}

func (m *Manager) readyLocked(j *job, in Input, allowed map[int]bool) []Ready {
	var ready []Ready
	for _, track := range in.Tracks {
		if !allowed[track.Index] {
			continue
		}
		t := j.tracks[track.Index]
		if t == nil || t.state != "ready" {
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
				t.state = "unknown"
				continue
			}
			g = &grant{id: id, owner: in.Owner, playback: in.PlaybackID, item: in.ItemID, jobKey: j.key, index: track.Index, artifact: t.artifact, format: t.format, input: in, last: time.Now()}
			m.grants[id] = g
		} else {
			if !m.store.Has(t.artifact) {
				t.state = "unknown"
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

func (m *Manager) startLocked(j *job) {
	if m.active >= m.cfg.Workers {
		return
	}
	// Do not re-probe known failures on every Web poll.
	wanted := false
	for _, t := range j.tracks {
		if t.state == "unknown" || t.state != "ready" && time.Since(t.checked) >= retryDelay || t.state == "ready" && time.Since(t.checked) >= probeLifetime {
			wanted = true
			break
		}
	}
	if !wanted {
		return
	}
	ctx, cancel := context.WithTimeout(m.ctx, m.cfg.WorkTimeout)
	j.cancel = cancel
	j.running = true
	m.active++
	m.wg.Add(1)
	go m.run(ctx, j)
}

func (m *Manager) run(ctx context.Context, j *job) {
	defer m.wg.Done()
	defer func() {
		m.mu.Lock()
		j.running = false
		j.cancel()
		j.cancel = nil
		m.active--
		m.signalLocked(j)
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
		in, ok := m.inputLocked(j, index, false)
		probe := t.state == "unknown" || t.state != "ready" && time.Since(t.checked) >= retryDelay || t.state == "ready" && time.Since(t.checked) >= probeLifetime
		if probe {
			t.state = "probing"
			t.reason = ""
			m.signalLocked(j)
		}
		m.mu.Unlock()
		if !ok {
			return
		}
		if !probe {
			continue
		}
		if probes >= 4 {
			m.mu.Lock()
			t.state = "unknown"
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
		if err != nil {
			m.failed(j, t, "upstream_unavailable")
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
// or widen worker priority: recovery used to supply that predicate, so keep the
// active-playback and explicit-probe boundary now that it is gone.
func selectedInput(v *viewer) bool {
	return (v.playback || v.probe) && v.selected != nil && *v.selected >= 0
}

func (m *Manager) inputLocked(j *job, index int, selectedOnly bool) (Input, bool) {
	for _, v := range j.viewers {
		if !selectedOnly {
			return v.input, true
		}
		if selectedInput(v) && *v.selected == index {
			return v.input, true
		}
	}
	return Input{}, false
}

func (m *Manager) failed(j *job, t *trackState, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.state = "unavailable"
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
		t.state = "unavailable"
		t.reason = "canceled_or_timeout"
		t.checked = time.Now()
		m.signalLocked(j)
		return
	}
	if putErr != nil {
		t.state = "unavailable"
		t.reason = "cache_capacity_or_storage"
	} else {
		t.state = "ready"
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
		delete(j.viewers, viewerKey(owner, playbackID))
		if len(j.viewers) == 0 && j.cancel != nil {
			j.cancel()
		}
	}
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
	for _, j := range m.jobs {
		v := JobView{ID: j.id, ItemID: j.itemID, SourceID: j.sourceID, SourceName: j.name, SourceSize: j.size, State: "idle", CreatedAt: j.created, UpdatedAt: j.updated, Viewers: len(j.viewers), Tracks: []TrackView{}}
		if j.running {
			v.State = "preparing"
		}
		for _, t := range j.tracks {
			size := int64(0)
			if t.artifact != "" && m.store.Has(t.artifact) {
				size = t.bytes
			}
			v.Tracks = append(v.Tracks, TrackView{Index: t.track.Index, Language: safeLabel(t.track.Language), Name: safeLabel(t.track.Name), State: t.state, Format: t.format, Bytes: size, Cues: t.cues, Reason: t.reason})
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
