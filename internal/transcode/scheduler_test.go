package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fakeTimeline(segments int) Timeline {
	cuts := make([]int64, segments+1)
	for i := range cuts {
		cuts[i] = int64(i) * 4 * TicksPerSecond
	}
	return Timeline{Cuts: cuts, Keys: cuts[:segments]}
}

func fakeSource(size int64) Source {
	media := testMedia()
	media.Size = size
	return Source{
		Media: media,
		Open: func(ctx context.Context, _, length int64) (io.ReadCloser, context.Context, error) {
			return io.NopCloser(strings.NewReader(strings.Repeat("x", int(length)))), ctx, nil
		},
	}
}

func fakePlan() Plan {
	return Plan{Container: "mp4", Video: Stream{Index: 0, Type: "Video", Codec: "h264"}, Audio: Stream{Index: 1, Type: "Audio", Codec: "aac", Channels: 2}, AudioCodec: "copy", AudioChannels: 2, Reason: "container_remux"}
}

func newFakeManager(t *testing.T, cfg Config, deps runtimeDeps) *Manager {
	t.Helper()
	cfg.Workers = max(1, cfg.Workers)
	if cfg.MaxJobs == 0 {
		cfg.MaxJobs = 8
	}
	if cfg.CacheBytes == 0 {
		cfg.CacheBytes = 16 << 20
	}
	if cfg.IdleTTL == 0 {
		cfg.IdleTTL = time.Hour
	}
	if cfg.WorkTimeout == 0 {
		cfg.WorkTimeout = 5 * time.Second
	}
	def := defaultRuntimeDeps(cfg)
	if deps.probe == nil {
		deps.probe = func(context.Context, Source) (Timeline, error) { return fakeTimeline(20), nil }
	}
	if deps.now == nil {
		deps.now = def.now
	}
	if deps.retryBackoff == nil {
		deps.retryBackoff = func(int) time.Duration { return 0 }
	}
	if deps.maxJobsPerOwner == 0 {
		deps.maxJobsPerOwner = def.maxJobsPerOwner
	}
	if deps.unpreparedTTL == 0 {
		deps.unpreparedTTL = def.unpreparedTTL
	}
	m, err := startManager(context.Background(), cfg, t.TempDir(), nil, "fake", map[string]bool{"aac": true, "eac3": true}, deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func emitFakeSegment(spec runSpec, index int) error {
	if spec.Allow != nil {
		if err := spec.Allow(index); err != nil {
			return err
		}
	}
	w, err := spec.Writer(index)
	if err != nil || w == nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "seg-%d", index); err != nil {
		w.abort()
		return err
	}
	return spec.Commit(index, w)
}

func mustCreateJob(t *testing.T, m *Manager, owner, item string) string {
	t.Helper()
	id, err := m.Create(Identity{Owner: owner, ItemID: item}, fakeSource(1024), fakePlan(), 0)
	if err != nil {
		t.Fatalf("Create(%s,%s): %v", owner, item, err)
	}
	return id
}

func mustOpenSeg(t *testing.T, ctx context.Context, m *Manager, owner, id string, index int) {
	t.Helper()
	f, n, err := m.Open(ctx, owner, id, index)
	if err != nil || n == 0 {
		if f != nil {
			_ = f.Close()
		}
		t.Fatalf("Open(%s,%d): n=%d err=%v", owner, index, n, err)
	}
	_ = f.Close()
}

func newFFmpegFixtureManager(t *testing.T, cfg Config, wrap func(Source) Source) (*Manager, Source, Plan) {
	t.Helper()
	source := fileSource(t, ffmpegFixture(t, "mkv"), "mkv", 40*TicksPerSecond)
	plan, err := Choose(source.Media, Request{Profile: testProfile("2")})
	if err != nil {
		t.Fatal(err)
	}
	if wrap != nil {
		source = wrap(source)
	}
	cfg.CacheDir = t.TempDir()
	m, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m, source, *plan
}

func TestManagerPerOwnerCapPreservesPeerCapacity(t *testing.T) {
	m, source, plan := newFFmpegFixtureManager(t, Config{Workers: 1, MaxJobs: 4, CacheBytes: 16 << 20}, nil)
	for range 6 {
		if _, err := m.Create(Identity{Owner: "owner-a", ItemID: "item"}, source, plan, 0); err != nil {
			t.Fatalf("owner-a Create failed: %v", err)
		}
	}
	if _, err := m.Create(Identity{Owner: "owner-b", ItemID: "item"}, source, plan, 0); err != nil {
		t.Fatalf("owner-b Create starved by owner-a: %v", err)
	}
}

func TestSchedulerPerOwnerEvictionProtectsBusyAndUnpreparedTTL(t *testing.T) {
	var mu sync.Mutex
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	advance := func(d time.Duration) { mu.Lock(); clock = clock.Add(d); mu.Unlock() }

	runStarted, releaseRun := make(chan struct{}, 4), make(chan struct{})
	m := newFakeManager(t, Config{Workers: 2, MaxJobs: 4, IdleTTL: time.Hour}, runtimeDeps{
		now: now, unpreparedTTL: 2 * time.Minute, maxJobsPerOwner: 2,
		run: func(ctx context.Context, spec runSpec) error {
			select {
			case runStarted <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-releaseRun:
				return emitFakeSegment(spec, spec.Start)
			}
		},
	})

	id1 := mustCreateJob(t, m, "owner-a", "i1")
	advance(time.Second)
	id2 := mustCreateJob(t, m, "owner-a", "i2")
	advance(time.Second)
	id3 := mustCreateJob(t, m, "owner-a", "i3")
	if m.OwnsItem("owner-a", id1, "i1") || !m.OwnsItem("owner-a", id2, "i2") || !m.OwnsItem("owner-a", id3, "i3") {
		t.Fatalf("oldest idle job not evicted: id1=%v id2=%v id3=%v", m.OwnsItem("owner-a", id1, "i1"), m.OwnsItem("owner-a", id2, "i2"), m.OwnsItem("owner-a", id3, "i3"))
	}
	if _, err := m.Manifest(context.Background(), "owner-a", id2); err != nil {
		t.Fatal(err)
	}
	advance(3 * time.Minute)
	m.sweepOnce()
	if !m.OwnsItem("owner-a", id2, "i2") || m.OwnsItem("owner-a", id3, "i3") {
		t.Fatalf("unprepared TTL mismatch: prepared=%v unprepared=%v", m.OwnsItem("owner-a", id2, "i2"), m.OwnsItem("owner-a", id3, "i3"))
	}

	id4 := mustCreateJob(t, m, "owner-a", "i4")
	waitCtx, cancelWait := context.WithCancel(context.Background())
	defer cancelWait()
	var wg sync.WaitGroup
	for _, id := range []string{id2, id4} {
		wg.Add(1)
		go func(jobID string) {
			defer wg.Done()
			if f, _, _ := m.Open(waitCtx, "owner-a", jobID, 0); f != nil {
				_ = f.Close()
			}
		}(id)
	}
	<-runStarted
	<-runStarted
	if _, err := m.Create(Identity{Owner: "owner-a", ItemID: "i5"}, fakeSource(1024), fakePlan(), 0); !errors.Is(err, ErrCapacity) {
		t.Fatalf("busy owner Create = %v, want ErrCapacity", err)
	}
	mustCreateJob(t, m, "owner-b", "peer")
	close(releaseRun)
	cancelWait()
	wg.Wait()
}

func openAsync(ctx context.Context, m *Manager, owner, id string, index int) <-chan error {
	ch := make(chan error, 1)
	go func() {
		f, _, err := m.Open(ctx, owner, id, index)
		if f != nil {
			_ = f.Close()
		}
		ch <- err
	}()
	return ch
}

func TestSchedulerEndedQueuedJobsDoNotExhaustCapacity(t *testing.T) {
	started, release := make(chan struct{}, 1), make(chan struct{})
	m := newFakeManager(t, Config{Workers: 1, MaxJobs: 3}, runtimeDeps{
		maxJobsPerOwner: 3,
		run: func(ctx context.Context, spec runSpec) error {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-release:
				return emitFakeSegment(spec, spec.Start)
			}
		},
	})
	blocker := mustCreateJob(t, m, "owner-1", "item")
	waitBlocker := openAsync(context.Background(), m, "owner-1", blocker, 0)
	<-started

	for i := range 6 {
		owner := fmt.Sprintf("churn-%d", i)
		id := mustCreateJob(t, m, owner, "item")
		done := openAsync(context.Background(), m, owner, id, 0)
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			m.mu.Lock()
			queued := m.jobs[id] != nil && m.jobs[id].queued
			m.mu.Unlock()
			if queued {
				break
			}
		}
		if !m.End(owner, id) {
			t.Fatalf("churn end %d returned false", i)
		}
		if err := <-done; !errors.Is(err, ErrNotFound) {
			t.Fatalf("ended job error = %v, want ErrNotFound", err)
		}
	}
	live := mustCreateJob(t, m, "live", "item")
	liveDone := openAsync(context.Background(), m, "live", live, 0)
	close(release)
	if err := <-waitBlocker; err != nil {
		t.Fatalf("blocker: %v", err)
	}
	if err := <-liveDone; err != nil {
		t.Fatalf("live job failed after queued churn: %v", err)
	}
}

func TestManagerAdjacentDemandReusesSingleProducerRun(t *testing.T) {
	m, source, plan := newFFmpegFixtureManager(t, Config{Workers: 1, CacheBytes: 32 << 20}, nil)
	id, err := m.Create(Identity{Owner: "owner", ItemID: "item"}, source, plan, 0)
	if err != nil {
		t.Fatal(err)
	}
	for index := range 6 {
		mustOpenSeg(t, context.Background(), m, "owner", id, index)
	}
	m.publishObservation()
	if snap := m.Snapshot(); len(snap.Jobs) != 1 || snap.Jobs[0].Runs != 1 {
		t.Fatalf("sequential 6 segments used runs=%d (jobs=%d), want 1", snap.Jobs[0].Runs, len(snap.Jobs))
	}
}

func TestSchedulerBackpressureAndPeerSlotYield(t *testing.T) {
	parkedAt4 := make(chan struct{}, 1)
	var runs atomic.Int32
	m := newFakeManager(t, Config{Workers: 1, MaxJobs: 4}, runtimeDeps{
		parkDelay: 30 * time.Second,
		run: func(ctx context.Context, spec runSpec) error {
			runs.Add(1)
			for i := spec.Start; i < spec.End; i++ {
				if i == 4 {
					select {
					case parkedAt4 <- struct{}{}:
					default:
					}
				}
				if err := emitFakeSegment(spec, i); err != nil {
					return err
				}
			}
			return nil
		},
	})
	idA, idB := mustCreateJob(t, m, "owner-a", "item"), mustCreateJob(t, m, "owner-b", "item")
	mustOpenSeg(t, context.Background(), m, "owner-a", idA, 0)
	<-parkedAt4
	mustOpenSeg(t, context.Background(), m, "owner-a", idA, 1)
	mustOpenSeg(t, context.Background(), m, "owner-a", idA, 4)
	if got := runs.Load(); got != 1 {
		t.Fatalf("adjacent demand restarted producer: runs=%d, want 1", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	mustOpenSeg(t, ctx, m, "owner-b", idB, 0)
}

func TestSchedulerPreemptsOnSeekAndLossOfDemand(t *testing.T) {
	run1Started, run1Exited, run2Started := make(chan int, 2), make(chan struct{}), make(chan int, 2)
	var active, runCount atomic.Int32
	var badOverlap atomic.Bool

	m := newFakeManager(t, Config{Workers: 1, MaxJobs: 4}, runtimeDeps{
		preemptDelay: 0, parkDelay: 5 * time.Second,
		run: func(ctx context.Context, spec runSpec) error {
			if active.Add(1) > 1 {
				badOverlap.Store(true)
			}
			defer active.Add(-1)
			if runCount.Add(1) == 1 {
				run1Started <- spec.Start
				<-ctx.Done()
				if w, err := spec.Writer(spec.Start); err == nil && w != nil {
					w.abort()
					badOverlap.Store(true)
				}
				close(run1Exited)
				return context.Cause(ctx)
			}
			run2Started <- spec.Start
			return emitFakeSegment(spec, spec.Start)
		},
	})
	id := mustCreateJob(t, m, "owner", "item")
	ctx0, cancel0 := context.WithCancel(context.Background())
	done0 := openAsync(ctx0, m, "owner", id, 0)
	if start := <-run1Started; start != 0 {
		t.Fatalf("run 1 start = %d, want 0", start)
	}
	done12 := openAsync(context.Background(), m, "owner", id, 12)
	select {
	case <-run1Exited:
		t.Fatal("preempted while in-window waiter 0 was still active")
	case <-time.After(30 * time.Millisecond):
	}
	cancel0()
	if err := <-done0; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter 0 = %v, want context.Canceled", err)
	}
	<-run1Exited
	if start := <-run2Started; start != 12 {
		t.Fatalf("run 2 start = %d, want 12", start)
	}
	if err := <-done12; err != nil || badOverlap.Load() {
		t.Fatalf("seek 12 err=%v overlap=%v", err, badOverlap.Load())
	}

	// Loss of all demand before commit must also preempt promptly.
	id2 := mustCreateJob(t, m, "owner", "item2")
	runCount.Store(0)
	run1Exited = make(chan struct{})
	ctxAbandon, cancelAbandon := context.WithCancel(context.Background())
	abandoned := openAsync(ctxAbandon, m, "owner", id2, 0)
	<-run1Started
	cancelAbandon()
	<-abandoned
	select {
	case <-run1Exited:
	case <-time.After(2 * time.Second):
		t.Fatal("abandoned run was not preempted")
	}
}

func TestSchedulerTransientRecoveryBoundsAndTerminalErrors(t *testing.T) {
	t.Run("transient recovery and consecutive cap", func(t *testing.T) {
		var attempts atomic.Int32
		m := newFakeManager(t, Config{Workers: 1, MaxJobs: 4}, runtimeDeps{
			parkDelay: 0,
			run: func(ctx context.Context, spec runSpec) error {
				if attempts.Add(1) == 2 {
					return emitFakeSegment(spec, spec.Start)
				}
				return ErrWorker
			},
		})
		id := mustCreateJob(t, m, "owner", "item")
		if _, _, err := m.Open(context.Background(), "owner", id, 0); !errors.Is(err, ErrWorker) {
			t.Fatalf("attempt 1 = %v, want ErrWorker", err)
		}
		mustOpenSeg(t, context.Background(), m, "owner", id, 0)
		for i := range maxTransientFailures {
			if _, _, err := m.Open(context.Background(), "owner", id, 5); !errors.Is(err, ErrWorker) {
				t.Fatalf("failure %d = %v, want ErrWorker", i+1, err)
			}
		}
		before := attempts.Load()
		if _, _, err := m.Open(context.Background(), "owner", id, 5); !errors.Is(err, ErrWorker) || attempts.Load() != before {
			t.Fatalf("post-budget err=%v attempts=%d->%d", err, before, attempts.Load())
		}
	})

	for _, tc := range []struct {
		name      string
		err, want error
	}{
		{"index", ErrIndex, ErrIndex},
		{"unsupported", ErrUnsupported, ErrUnsupported},
		{"track_mismatch", errTrackMismatch, ErrSource},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			m := newFakeManager(t, Config{Workers: 1, MaxJobs: 4}, runtimeDeps{
				run: func(context.Context, runSpec) error { attempts.Add(1); return tc.err },
			})
			id := mustCreateJob(t, m, "owner", "item")
			for range 2 {
				if _, _, err := m.Open(context.Background(), "owner", id, 0); !errors.Is(err, tc.want) {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
			}
			if attempts.Load() != 1 {
				t.Fatalf("deterministic failure retried: attempts=%d", attempts.Load())
			}
		})
	}
}

func TestManagerTransientSourceFailureRecoversOnNextDemand(t *testing.T) {
	var failWorkerOpens atomic.Bool
	m, source, plan := newFFmpegFixtureManager(t, Config{Workers: 1, CacheBytes: 32 << 20, WorkTimeout: 10 * time.Second}, func(base Source) Source {
		return Source{Media: base.Media, Open: func(ctx context.Context, offset, length int64) (io.ReadCloser, context.Context, error) {
			if failWorkerOpens.Load() {
				return nil, nil, ErrSource
			}
			return base.Open(ctx, offset, length)
		}}
	})
	id, err := m.Create(Identity{Owner: "owner", ItemID: "item"}, source, plan, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Manifest(context.Background(), "owner", id); err != nil {
		t.Fatal(err)
	}
	failWorkerOpens.Store(true)
	if f, _, err := m.Open(context.Background(), "owner", id, 0); err == nil {
		_ = f.Close()
		t.Fatal("expected transient failure")
	}
	failWorkerOpens.Store(false)
	mustOpenSeg(t, context.Background(), m, "owner", id, 0)
}

func TestServeInputChunksLargeRangeAndClosesEachChunk(t *testing.T) {
	const total = int64(3<<20 + 512)
	var lengths []int64
	var active atomic.Int32
	var overlapped atomic.Bool
	source := Source{
		Media: MediaSource{Size: total},
		Open: func(ctx context.Context, _, length int64) (io.ReadCloser, context.Context, error) {
			if active.Add(1) > 1 {
				overlapped.Store(true)
			}
			lengths = append(lengths, length)
			var once sync.Once
			return sectionCloser{
				Reader: io.LimitReader(strings.NewReader(strings.Repeat("a", int(length))), length),
				Closer: closeFunc(func() error { once.Do(func() { active.Add(-1) }); return nil }),
			}, ctx, nil
		},
	}
	m := &Manager{inputs: map[string]*job{"k": {source: source, ctx: context.Background(), running: true}}}
	rec := httptest.NewRecorder()
	m.serveInput(rec, httptest.NewRequest(http.MethodGet, "/input/k", nil))
	if rec.Code != http.StatusOK || int64(rec.Body.Len()) != total || len(lengths) != 3 || lengths[0] != 1<<20 || lengths[1] != 2<<20 || lengths[2] != 512 || overlapped.Load() || active.Load() != 0 {
		t.Fatalf("status=%d bytes=%d lengths=%v overlap=%v active=%d", rec.Code, rec.Body.Len(), lengths, overlapped.Load(), active.Load())
	}
}

type closeFunc func() error

func (f closeFunc) Close() error { return f() }
