//go:build unix

package transcode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

const (
	initialInputChunkBytes = 1 << 20
	maxInputChunkBytes     = 8 << 20
)

type Manager struct {
	cfg         Config
	deps        runtimeDeps
	ctx         context.Context
	cancel      context.CancelFunc
	mu          sync.Mutex
	jobs        map[string]*job
	inputs      map[string]*runClaim
	queue       []*job
	queueWake   chan struct{}
	probes      chan struct{}
	cache       *catalog
	lock        *os.File
	server      *http.Server
	inputBase   string
	version     string
	decoders    map[string]bool
	closed      bool
	wg          sync.WaitGroup
	observation atomic.Pointer[Observation]
	recent      []JobView
}

type prepareAttempt struct {
	done chan struct{}
	err  error
}

type job struct {
	playbackID, replacement string
	id                      string
	identity                Identity
	source                  Source
	plan                    Plan
	initial                 int64
	ctx                     context.Context
	cancel                  context.CancelFunc
	timeline                Timeline
	prepare                 *prepareAttempt
	everPrepared            bool
	preparing               bool
	changed                 chan struct{}
	demands                 map[int]*demand
	nextDemand              uint64
	queued, closed          bool
	state, failure          string
	terminalFailure         string
	transientFailures       int
	retryAfter              time.Time
	run                     *runClaim
	waitingHorizon          bool
	retireOnStop            bool
	stopRequested           bool
	runStart, runCursor     int
	runNext, runLastServed  int
	runHorizon              int
	preemptTimer            *time.Timer
	retryTimer              *time.Timer
	generation              uint64
	runs                    int
	pid                     int
	init                    []byte
	tracks                  []movieTrack
	created, lastUse        time.Time
	position                *int64
	paused                  *bool
	positionAt              *time.Time
	requested, produced     int64
	runStarted              time.Time
	runActiveSince          time.Time
	runActiveDuration       time.Duration
	runStartTicks           int64
}
type demand struct {
	count int
	order uint64
	err   error
}

func New(ctx context.Context, cfg Config) (*Manager, error) {
	if cfg.Workers == 0 {
		cfg.Workers = 4
	}
	if cfg.Workers < 1 || cfg.Workers > 32 {
		return nil, fmt.Errorf("audio worker limit must be between 1 and 32")
	}
	if cfg.CacheBytes == 0 {
		cfg.CacheBytes = 4 << 30
	}
	if cfg.CacheBytes < 16<<20 {
		return nil, fmt.Errorf("audio cache budget must be at least 16 MiB")
	}
	if cfg.MaxJobs == 0 {
		cfg.MaxJobs = 128
	}
	if cfg.MaxJobs < cfg.Workers || cfg.MaxJobs > 1024 {
		return nil, fmt.Errorf("invalid audio playback limit")
	}
	if cfg.IdleTTL == 0 {
		cfg.IdleTTL = 6 * time.Hour
	}
	if cfg.WorkTimeout == 0 {
		cfg.WorkTimeout = 90 * time.Second
	}
	if cfg.FFmpegPath == "" {
		cfg.FFmpegPath = "ffmpeg"
	}
	path, err := exec.LookPath(cfg.FFmpegPath)
	if err != nil {
		return nil, fmt.Errorf("audio conversion requires ffmpeg: %w", err)
	}
	cfg.FFmpegPath = path
	version, decoders, err := checkFFmpeg(ctx, path)
	if err != nil {
		return nil, err
	}
	if cfg.CacheDir == "" {
		return nil, fmt.Errorf("audio cache directory is required")
	}
	root, lock, err := openCache(cfg.CacheDir)
	if err != nil {
		return nil, err
	}
	return startManager(ctx, cfg, root, lock, version, decoders, defaultRuntimeDeps(cfg))
}

func startManager(ctx context.Context, cfg Config, root string, lock *os.File, version string, decoders map[string]bool, deps runtimeDeps) (*Manager, error) {
	ctx, cancel := context.WithCancel(ctx)
	m := &Manager{cfg: cfg, deps: deps, ctx: ctx, cancel: cancel, jobs: map[string]*job{}, inputs: map[string]*runClaim{}, queueWake: make(chan struct{}, 1), probes: make(chan struct{}, cfg.Workers), cache: &catalog{root: root, budget: cfg.CacheBytes, entries: map[string]*artifact{}}, lock: lock, version: version, decoders: decoders}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		if lock != nil {
			_ = lock.Close()
		}
		return nil, err
	}
	m.inputBase = "http://" + listener.Addr().String() + "/input/"
	m.server = &http.Server{Handler: http.HandlerFunc(m.serveInput), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	m.wg.Add(1)
	go func() { defer m.wg.Done(); _ = m.server.Serve(listener) }()
	for i := 0; i < cfg.Workers; i++ {
		m.wg.Add(1)
		go m.worker()
	}
	m.publishObservation()
	m.wg.Add(1)
	go m.observe()
	m.wg.Add(1)
	go m.maintain()
	return m, nil
}

func token() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("crypto/rand unavailable")
	}
	return hex.EncodeToString(b[:])
}

func checkFFmpeg(ctx context.Context, path string) (string, map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var version string
	decoders := map[string]bool{}
	for _, flag := range []string{"-version", "-encoders", "-decoders", "-muxers", "-bsfs"} {
		out, err := exec.CommandContext(ctx, path, "-hide_banner", flag).Output()
		if err != nil || len(out) > 2<<20 {
			return "", nil, fmt.Errorf("unable to verify ffmpeg %s", flag)
		}
		s := string(out)
		switch flag {
		case "-version":
			version = strings.SplitN(s, "\n", 2)[0]
		case "-encoders":
			if !strings.Contains(s, " aac ") {
				return "", nil, fmt.Errorf("ffmpeg AAC encoder is unavailable")
			}
		case "-muxers":
			if !strings.Contains(s, " mp4 ") {
				return "", nil, fmt.Errorf("ffmpeg MP4 muxer is unavailable")
			}
		case "-bsfs":
			if !strings.Contains(s, "hevc_mp4toannexb") || !strings.Contains(s, "extract_extradata") {
				return "", nil, fmt.Errorf("ffmpeg video packet filters are unavailable")
			}
		case "-decoders":
			for _, line := range strings.Split(s, "\n") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					decoders[fields[1]] = true
				}
			}
		}
	}
	decoders["dts"] = decoders["dca"]
	return version, decoders, nil
}

func openCache(dir string) (string, *os.File, error) {
	if err := os.MkdirAll(dir, 0750); err != nil {
		return "", nil, err
	}
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return "", nil, fmt.Errorf("audio cache must be a directory, not a symlink")
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "", nil, err
	}
	fail := func(err error) (string, *os.File, error) { _ = lock.Close(); return "", nil, err }
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fail(fmt.Errorf("audio cache is already in use"))
	}
	marker := filepath.Join(dir, ".gateway-audio-cache")
	b, err := os.ReadFile(marker)
	if errors.Is(err, os.ErrNotExist) {
		entries, e := os.ReadDir(dir)
		if e != nil {
			return fail(e)
		}
		for _, entry := range entries {
			if entry.Name() != ".lock" {
				return fail(fmt.Errorf("audio cache directory is not empty or gateway-owned"))
			}
		}
		if err = os.WriteFile(marker, []byte("gateway-audio-cache-v1\n"), 0600); err != nil {
			return fail(err)
		}
	} else if err != nil || string(b) != "gateway-audio-cache-v1\n" {
		return fail(fmt.Errorf("audio cache ownership marker is invalid"))
	}
	root := filepath.Join(dir, "segments")
	if err = os.RemoveAll(root); err != nil {
		return fail(err)
	}
	if err = os.Mkdir(root, 0700); err != nil {
		return fail(err)
	}
	return root, lock, nil
}

// Create registers an immutable plan. Source metadata and media are loaded only
// when the player requests its manifest or segments.
func (m *Manager) Create(identity Identity, source Source, plan Plan, start int64) (string, error) {
	if source.Open == nil || identity.Owner == "" || plan.AudioCodec != "copy" && !m.decoders[plan.Audio.Codec] {
		return "", ErrUnsupported
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return "", ErrNotFound
	}
	now := m.now()
	m.reapExpiredLocked(now)
	ownerCap := m.deps.maxJobsPerOwner
	if ownerCap <= 0 {
		ownerCap = defaultMaxJobsPerOwner(m.cfg.MaxJobs)
	}
	ownerCount := 0
	for _, existing := range m.jobs {
		if existing.identity.Owner == identity.Owner {
			ownerCount++
		}
	}
	if ownerCount >= ownerCap || len(m.jobs) >= m.cfg.MaxJobs {
		if m.evictOldestIdleOwnerJobLocked(identity.Owner) {
			ownerCount--
		}
	}
	if ownerCount >= ownerCap || len(m.jobs) >= m.cfg.MaxJobs {
		return "", ErrCapacity
	}
	id := "eag-" + token()
	ctx, cancel := context.WithCancel(m.ctx)
	j := &job{id: id, identity: identity, source: source, plan: plan, initial: start, ctx: ctx, cancel: cancel, changed: make(chan struct{}), demands: map[int]*demand{}, state: "ready", runNext: -1, runLastServed: -1, created: now, lastUse: now}
	m.jobs[id] = j
	j.playbackID = id
	return id, nil
}

func (m *Manager) isIdleLocked(j *job) bool {
	return !j.closed && j.run == nil && !j.queued && !j.preparing && len(j.demands) == 0
}

func (m *Manager) jobExpiredLocked(j *job, now time.Time) bool {
	if !m.isIdleLocked(j) {
		return false
	}
	ttl := m.cfg.IdleTTL
	if !j.everPrepared || j.retireOnStop {
		unprepared := m.deps.unpreparedTTL
		if unprepared <= 0 {
			unprepared = defaultUnpreparedTTL
		}
		ttl = min(ttl, unprepared)
	}
	return now.Sub(j.lastUse) > ttl
}

func (m *Manager) reapExpiredLocked(now time.Time) {
	for _, j := range sortedJobs(m.jobs) {
		if m.jobExpiredLocked(j, now) {
			m.end(j)
		}
	}
}

func (m *Manager) evictOldestIdleOwnerJobLocked(owner string) bool {
	var oldest *job
	for _, j := range m.jobs {
		if j.identity.Owner != owner || !m.isIdleLocked(j) {
			continue
		}
		if oldest == nil || j.lastUse.Before(oldest.lastUse) ||
			(j.lastUse.Equal(oldest.lastUse) && (j.created.Before(oldest.created) || (j.created.Equal(oldest.created) && j.id < oldest.id))) {
			oldest = j
		}
	}
	if oldest == nil {
		return false
	}
	m.end(oldest)
	return true
}

func (m *Manager) get(owner, id string) (*job, error) {
	j := m.jobs[id]
	if j == nil || j.closed || j.identity.Owner != owner {
		return nil, ErrNotFound
	}
	return j, nil
}

func (m *Manager) OwnsItem(owner, id, itemID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, err := m.get(owner, id)
	return err == nil && j.identity.ItemID == itemID
}

func (m *Manager) Container(owner, id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, err := m.get(owner, id)
	if err != nil {
		return ""
	}
	return j.plan.Container
}
func changed(j *job) { close(j.changed); j.changed = make(chan struct{}) }

func (m *Manager) prepare(ctx context.Context, owner, id string) (*job, error) {
retry:
	m.mu.Lock()
	j, err := m.get(owner, id)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	now := m.now()
	j.lastUse = now
	if j.everPrepared {
		m.mu.Unlock()
		return j, nil
	}
	if j.terminalFailure != "" {
		err := codeError(j.terminalFailure)
		m.mu.Unlock()
		return nil, err
	}
	if j.prepare == nil {
		if !j.retryAfter.IsZero() && now.Before(j.retryAfter) {
			wait, ch := j.retryAfter.Sub(now), j.changed
			m.mu.Unlock()
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-j.ctx.Done():
				timer.Stop()
				return nil, ErrNotFound
			case <-ch:
				timer.Stop()
			case <-timer.C:
			}
			goto retry
		}
		attempt := &prepareAttempt{done: make(chan struct{})}
		j.prepare, j.preparing, j.state, j.failure = attempt, true, "preparing", ""
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			probeCtx, cancel := context.WithTimeout(j.ctx, 30*time.Second)
			defer cancel()
			var timeline Timeline
			var err error
			select {
			case m.probes <- struct{}{}:
				timeline, err = m.deps.probe(probeCtx, j.source, j.plan.Video)
				<-m.probes
			case <-probeCtx.Done():
				err = probeCtx.Err()
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			j.preparing, attempt.err = false, err
			if !j.closed {
				switch {
				case err == nil:
					j.timeline, j.everPrepared, j.transientFailures, j.failure, j.retryAfter, j.state = timeline, true, 0, "", time.Time{}, "ready"
				case errors.Is(err, context.Canceled):
					j.prepare, j.state = nil, "ready"
				default:
					if !isTerminalError(err) {
						j.prepare = nil
					}
					m.recordFailureLocked(j, err)
				}
			}
			close(attempt.done)
			changed(j)
		}()
	}
	attempt := j.prepare
	m.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-j.ctx.Done():
		return nil, ErrNotFound
	case <-attempt.done:
	}
	m.mu.Lock()
	closed := j.closed
	m.mu.Unlock()
	if closed {
		return nil, ErrNotFound
	}
	return j, attempt.err
}

func (m *Manager) Manifest(ctx context.Context, owner, id string) (string, error) {
	j, err := m.prepare(ctx, owner, id)
	if err != nil {
		return "", err
	}
	t := j.timeline
	var b strings.Builder
	target := int64(1)
	for i := 0; i < t.Len(); i++ {
		target = max(target, (t.Cuts[i+1]-t.Cuts[i]+TicksPerSecond-1)/TicksPerSecond)
	}
	version, extension := 7, "m4s"
	if j.plan.Container == "ts" {
		version, extension = 3, "ts"
	}
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:%d\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n", version, target)
	if j.plan.Container == "mp4" {
		b.WriteString("#EXT-X-MAP:URI=\"init.mp4\"\n")
	}
	for i := 0; i < t.Len(); i++ {
		fmt.Fprintf(&b, "#EXTINF:%s,\n%d.%s\n", seconds(t.Cuts[i+1]-t.Cuts[i]), i, extension)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String(), nil
}

// Open waits for one immutable artifact and returns a pinned reader. Init data
// is small bounded metadata and survives media-cache eviction for this plan.
func (m *Manager) Open(ctx context.Context, owner, id string, index int) (io.ReadSeekCloser, int64, error) {
	j, err := m.prepare(ctx, owner, id)
	if err != nil {
		return nil, 0, err
	}
	if index < -1 || index >= j.timeline.Len() {
		return nil, 0, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, m.cfg.WorkTimeout+10*time.Second)
	defer cancel()
	m.mu.Lock()
	if j.closed {
		m.mu.Unlock()
		return nil, 0, ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		m.mu.Unlock()
		return nil, 0, err
	}
	j.lastUse = m.now()
	if reader, size, ok := m.tryServeCachedLocked(j, index); ok {
		j.stopRequested = false
		m.mu.Unlock()
		return reader, size, nil
	}
	d := j.demands[index]
	if d == nil {
		j.nextDemand++
		d = &demand{order: j.nextDemand}
		j.demands[index] = d
	}
	d.count++
	if index >= 0 {
		m.cache.protect(j.id+"/"+strconv.Itoa(index), 1)
	}
	j.stopRequested = false
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		d.count--
		if index >= 0 {
			m.cache.protect(j.id+"/"+strconv.Itoa(index), -1)
		}
		if d.count == 0 && j.demands[index] == d {
			delete(j.demands, index)
			m.onDemandRemovedLocked(j)
		}
	}()
	for {
		m.mu.Lock()
		if j.closed {
			m.mu.Unlock()
			return nil, 0, ErrNotFound
		}
		j.lastUse = m.now()
		if d.err != nil {
			err := d.err
			m.mu.Unlock()
			return nil, 0, err
		}
		if reader, size, ok := m.tryServeCachedLocked(j, index); ok {
			m.mu.Unlock()
			return reader, size, nil
		}
		if j.terminalFailure != "" {
			err := codeError(j.terminalFailure)
			m.mu.Unlock()
			return nil, 0, err
		}
		if j.run != nil {
			if index >= 0 && index >= j.runCursor && index < j.runCursor+lookaheadSegments {
				j.requested = j.timeline.Cuts[index]
			}
			m.updateRunHorizonLocked(j)
		} else {
			m.scheduleLocked(j)
		}
		ch := j.changed
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-j.ctx.Done():
			return nil, 0, ErrNotFound
		case <-ch:
		}
	}
}

func (m *Manager) tryServeCachedLocked(j *job, index int) (io.ReadSeekCloser, int64, bool) {
	if index == -1 {
		if j.init == nil {
			return nil, 0, false
		}
		data := j.init
		if j.run != nil && j.runLastServed < j.runStart {
			j.runLastServed = j.runStart
			m.updateRunHorizonLocked(j)
		}
		return &memoryFile{Reader: strings.NewReader(string(data))}, int64(len(data)), true
	}
	f, err := m.cache.open(j.id + "/" + strconv.Itoa(index))
	if err != nil {
		return nil, 0, false
	}
	if j.run != nil && index >= j.runStart && index < j.runCursor+lookaheadSegments {
		if index > j.runLastServed {
			j.runLastServed = index
		}
		j.requested = j.timeline.Cuts[index]
		m.updateRunHorizonLocked(j)
	}
	return f, f.entry.size, true
}

type memoryFile struct{ *strings.Reader }

func (*memoryFile) Close() error { return nil }

func (m *Manager) StopEncoding(owner, id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, err := m.get(owner, id)
	if err != nil {
		return false
	}
	if j.retireOnStop {
		m.end(j)
		return true
	}
	if replacement, err := m.get(owner, j.replacement); err == nil && replacement.identity.ItemID == j.identity.ItemID {
		m.end(j)
		return true
	}
	j.generation++
	stopTimer(&j.preemptTimer)
	stopTimer(&j.retryTimer)
	m.dequeueRemoveLocked(j)
	if j.run != nil {
		j.run.cancel(context.Canceled)
	}
	for _, demand := range j.demands {
		demand.err = context.Canceled
	}
	clear(j.demands)
	j.stopRequested = true
	if j.terminalFailure == "" {
		j.failure, j.transientFailures, j.retryAfter = "", 0, time.Time{}
		if j.run == nil && !j.preparing {
			j.state = "ready"
		}
	}
	j.lastUse = m.now()
	changed(j)
	return true
}

// LinkReplacement records a newly negotiated stream for the same playback.
// The old plan remains usable until the client explicitly stops its encoding.
func (m *Manager) LinkReplacement(owner, previousID, nextID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	previous, e1 := m.get(owner, previousID)
	next, e2 := m.get(owner, nextID)
	if e1 != nil || e2 != nil || previous == next || previous.identity.ItemID != next.identity.ItemID {
		return
	}
	previous.replacement = nextID
	next.playbackID = previous.playbackID
	if previous.stopRequested {
		m.end(previous)
	}
}

// RetireOnStop marks an existing plan for retirement when the client switches
// the same item away from local conversion (for example to direct play or an
// upstream fallback). If stop-encoding already arrived, the old plan ends now.
func (m *Manager) RetireOnStop(owner, id, itemID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, err := m.get(owner, id)
	if err != nil || j.identity.ItemID != itemID {
		return
	}
	j.retireOnStop = true
	if j.stopRequested {
		m.end(j)
	}
}

// RetireSuperseded ends stale owner plans for the same item once playback
// transitions to a different play session (marked on PlaybackInfo or starting
// direct play/direct stream while an older local plan is idle).
func (m *Manager) RetireSuperseded(owner, itemID, activeID string, directPlayStart bool) {
	activeID = strings.TrimSpace(activeID)
	if activeID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if strings.HasPrefix(activeID, "eag-") {
		active, err := m.get(owner, activeID)
		if err != nil || active.identity.ItemID != itemID {
			return
		}
	}
	for _, j := range m.jobs {
		if j.identity.Owner != owner || j.identity.ItemID != itemID || j.id == activeID {
			continue
		}
		if j.retireOnStop || (directPlayStart && m.isIdleLocked(j)) {
			m.end(j)
		}
	}
}

func (m *Manager) End(owner, id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, err := m.get(owner, id)
	if err != nil {
		return false
	}
	m.end(j)
	return true
}
func (m *Manager) end(j *job) {
	j.closed = true
	j.state = "stopped"
	if j.terminalFailure != "" {
		j.state = "failed"
	}
	stopTimer(&j.preemptTimer)
	stopTimer(&j.retryTimer)
	m.dequeueRemoveLocked(j)
	j.cancel()
	j.generation++
	changed(j)
	delete(m.jobs, j.id)
	m.cache.dropPrefix(j.id + "/")
	m.recent = append(m.recent, m.jobView(j, nil))
	if len(m.recent) > 100 {
		m.recent = append([]JobView(nil), m.recent[len(m.recent)-100:]...)
	}
}

func (m *Manager) EndOwner(owner string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		if j.identity.Owner == owner {
			m.end(j)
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
		case <-ticker.C:
			m.sweepOnce()
		}
	}
}

func (m *Manager) sweepOnce() {
	now := m.now()
	m.mu.Lock()
	jobs := sortedJobs(m.jobs)
	m.mu.Unlock()
	valid := map[string]bool{}
	for _, j := range jobs {
		if _, checked := valid[j.identity.Owner]; !checked {
			ctx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
			valid[j.identity.Owner] = j.source.Valid == nil || j.source.Valid(ctx)
			cancel()
		}
		m.mu.Lock()
		if !j.closed && (!valid[j.identity.Owner] || m.jobExpiredLocked(j, now)) {
			m.end(j)
		}
		m.mu.Unlock()
	}
}

func (m *Manager) NotePlayback(owner, id string, position *int64, paused *bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, err := m.get(owner, id)
	if err != nil {
		return
	}
	now := m.now()
	j.lastUse = now
	if position != nil {
		value := *position
		j.positionAt = &now
		j.position = &value
	}
	if paused != nil {
		value := *paused
		j.paused = &value
		if value && j.waitingHorizon {
			changed(j)
		}
	}
}
func (m *Manager) HasActiveWork() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.inputs) > 0 {
		return true
	}
	for _, j := range m.jobs {
		if j.preparing || j.queued {
			return true
		}
	}
	return false
}

func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		m.wg.Wait()
		return nil
	}
	m.closed = true
	for _, j := range m.jobs {
		m.end(j)
	}
	m.cancel()
	m.mu.Unlock()
	if m.server != nil {
		_ = m.server.Close()
	}
	m.wg.Wait()
	err := os.RemoveAll(m.cache.root)
	if m.lock != nil {
		return errors.Join(err, m.lock.Close())
	}
	return err
}

func (m *Manager) serveInput(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/input/")
	m.mu.Lock()
	claim := m.inputs[key]
	if claim == nil || claim.ctx.Err() != nil {
		m.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	claim.inputHandlers.Add(1)
	m.mu.Unlock()
	defer claim.inputHandlers.Done()
	source := claim.job.source
	start, end := int64(0), source.Media.Size-1
	partial := false
	if raw := r.Header.Get("Range"); raw != "" {
		if !strings.HasPrefix(raw, "bytes=") || strings.Contains(raw, ",") {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		first, last, ok := strings.Cut(strings.TrimPrefix(raw, "bytes="), "-")
		if !ok {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		var err error
		if first == "" {
			n, e := strconv.ParseInt(last, 10, 64)
			err = e
			if err == nil && n <= 0 {
				err = ErrSource
			}
			start = max(0, source.Media.Size-n)
		} else {
			// Keep both parse results: a valid end must not clear a bad start.
			var endErr error
			start, err = strconv.ParseInt(first, 10, 64)
			if last != "" {
				end, endErr = strconv.ParseInt(last, 10, 64)
			}
			if err == nil {
				err = endErr
			}
		}
		if err != nil || start < 0 || end < start || start >= source.Media.Size {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		end = min(end, source.Media.Size-1)
		partial = true
	}
	requestCtx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(claim.ctx, cancel)
	defer func() { stop(); cancel() }()
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.Header().Set("Accept-Ranges", "bytes")
		return
	}
	chunkSize := int64(initialInputChunkBytes)
	headersSent := false
	for pos := start; pos <= end; {
		chunk := min(end-pos+1, chunkSize)
		if !copyInputChunk(w, requestCtx, source, pos, chunk, !headersSent, start, end, partial) {
			return
		}
		headersSent = true
		pos += chunk
		if chunkSize < maxInputChunkBytes {
			chunkSize = min(chunkSize*2, maxInputChunkBytes)
		}
	}
}

func copyInputChunk(w http.ResponseWriter, requestCtx context.Context, source Source, offset, length int64, sendHeaders bool, start, end int64, partial bool) bool {
	body, copyCtx, err := source.Open(requestCtx, offset, length)
	if err != nil {
		if sendHeaders && requestCtx.Err() == nil {
			http.Error(w, "media source unavailable", http.StatusBadGateway)
			return false
		}
		panic(http.ErrAbortHandler)
	}
	defer body.Close()
	writeDone := make(chan struct{})
	stopWrite := context.AfterFunc(copyCtx, func() {
		defer close(writeDone)
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now())
	})
	defer func() {
		if !stopWrite() {
			<-writeDone
		}
	}()
	if copyCtx.Err() != nil {
		panic(http.ErrAbortHandler)
	}
	if sendHeaders {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.Header().Set("Accept-Ranges", "bytes")
		if partial {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, source.Media.Size))
			w.WriteHeader(http.StatusPartialContent)
		}
	}
	if _, err = io.CopyN(w, body, length); err != nil || copyCtx.Err() != nil {
		panic(http.ErrAbortHandler)
	}
	return true
}

func errorCode(err error) string {
	switch {
	case errors.Is(err, ErrIndex):
		return "index_unavailable"
	case errors.Is(err, ErrUnsupported):
		return "media_not_supported"
	case errors.Is(err, ErrSource):
		return "source_unavailable"
	case errors.Is(err, ErrCapacity):
		return "capacity_exhausted"
	case errors.Is(err, context.DeadlineExceeded):
		return "work_timeout"
	default:
		return "worker_failed"
	}
}
func codeError(code string) error {
	switch code {
	case "index_unavailable":
		return ErrIndex
	case "media_not_supported":
		return ErrUnsupported
	case "source_unavailable":
		return ErrSource
	case "capacity_exhausted":
		return ErrCapacity
	default:
		return ErrWorker
	}
}

func sortedJobs(jobs map[string]*job) []*job {
	out := make([]*job, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, j)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].created.Equal(out[j].created) {
			return out[i].id > out[j].id
		}
		return out[i].created.After(out[j].created)
	})
	return out
}
