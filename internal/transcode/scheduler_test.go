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
	"testing/synctest"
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
	if err := m.server.Close(); err != nil {
		t.Fatal(err)
	}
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

func TestSchedulerPerOwnerEvictionProtectsBusyAndUnpreparedTTL(t *testing.T) {
	var mu sync.Mutex
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	advance := func(d time.Duration) { mu.Lock(); clock = clock.Add(d); mu.Unlock() }

	runStarted := make(chan struct{}, 2)
	m := newFakeManager(t, Config{Workers: 2, MaxJobs: 4, IdleTTL: time.Hour}, runtimeDeps{
		now: now, unpreparedTTL: 2 * time.Minute,
		run: func(ctx context.Context, spec runSpec) error {
			runStarted <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		},
	})

	for range 3 {
		mustCreateJob(t, m, "owner-a", "churn")
		advance(time.Second)
	}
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
	waitCtx, cancelWait := context.WithCancel(t.Context())
	defer cancelWait()
	wait2 := openAsync(waitCtx, m, "owner-a", id2, 0)
	wait4 := openAsync(waitCtx, m, "owner-a", id4, 0)
	<-runStarted
	<-runStarted
	if _, err := m.Create(Identity{Owner: "owner-a", ItemID: "i5"}, fakeSource(1024), fakePlan(), 0); !errors.Is(err, ErrCapacity) {
		t.Fatalf("busy owner Create = %v, want ErrCapacity", err)
	}
	mustCreateJob(t, m, "owner-b", "peer")
	cancelWait()
	<-wait2
	<-wait4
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
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		m := newFakeManager(t, Config{MaxJobs: 3}, runtimeDeps{
			run: func(ctx context.Context, spec runSpec) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release:
					return emitFakeSegment(spec, spec.Start)
				}
			},
		})
		waitBlocker := openAsync(t.Context(), m, "blocker", mustCreateJob(t, m, "blocker", "item"), 0)
		synctest.Wait()
		for range 6 {
			id := mustCreateJob(t, m, "churn", "item")
			done := openAsync(t.Context(), m, "churn", id, 0)
			synctest.Wait()
			if !m.jobs[id].queued || !m.End("churn", id) {
				t.Fatal("churn job was not queued and ended")
			}
			if err := <-done; !errors.Is(err, ErrNotFound) {
				t.Fatalf("ended job err = %v, want ErrNotFound", err)
			}
		}
		close(release)
		mustOpenSeg(t, t.Context(), m, "live", mustCreateJob(t, m, "live", "item"), 0)
		if err := <-waitBlocker; err != nil {
			t.Fatalf("blocker: %v", err)
		}
	})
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
	synctest.Test(t, func(t *testing.T) {
		boundary := make(chan struct{})
		m := newFakeManager(t, Config{}, runtimeDeps{
			parkDelay: 30 * time.Second,
			run: func(ctx context.Context, spec runSpec) error {
				for index := spec.Start; index < spec.End; index++ {
					if spec.Start == 0 && index == 5 {
						select {
						case <-boundary:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					if err := emitFakeSegment(spec, index); err != nil {
						return err
					}
				}
				return nil
			},
		})
		ownerJob, peerJob := mustCreateJob(t, m, "owner", "item"), mustCreateJob(t, m, "peer", "item")
		mustOpenSeg(t, t.Context(), m, "owner", ownerJob, 0)
		synctest.Wait()
		if m.cache.has(ownerJob + "/4") {
			t.Error("produced past lookahead without new demand")
		}
		mustOpenSeg(t, t.Context(), m, "owner", ownerJob, 4)
		if runs := m.jobs[ownerJob].runs; runs != 1 {
			t.Fatalf("adjacent demand used %d runs, want 1", runs)
		}
		ownerDone := openAsync(t.Context(), m, "owner", ownerJob, 5)
		peerDone := openAsync(t.Context(), m, "peer", peerJob, 0)
		synctest.Wait()
		close(boundary)
		for _, done := range []<-chan error{peerDone, ownerDone} {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		if runs := m.jobs[ownerJob].runs; runs != 2 {
			t.Fatalf("contested boundary used %d owner runs, want yield and resume", runs)
		}
	})
}

func TestSchedulerJoinsInputBeforeNextRunAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inputs, finish := make(chan string, 2), make(chan struct{})
		m := newFakeManager(t, Config{}, runtimeDeps{
			run: func(ctx context.Context, spec runSpec) error {
				inputs <- spec.Input
				if spec.Start == 0 {
					select {
					case <-finish:
						return emitFakeSegment(spec, 0)
					case <-ctx.Done():
					}
				}
				<-ctx.Done()
				return ctx.Err()
			},
		})
		closing := make(chan chan struct{}, 1)
		source := fakeSource(1)
		source.Open = func(ctx context.Context, _, _ int64) (io.ReadCloser, context.Context, error) {
			return sectionCloser{strings.NewReader("x"), closeFunc(func() error {
				release := make(chan struct{})
				closing <- release
				<-release
				return nil
			})}, ctx, nil
		}
		id, err := m.Create(Identity{Owner: "owner", ItemID: "item"}, source, fakePlan(), 0)
		if err != nil {
			t.Fatal(err)
		}
		blockClose := func(input string) func() {
			go m.serveInput(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, input, nil))
			release := <-closing
			unblock := sync.OnceFunc(func() { close(release) })
			t.Cleanup(unblock)
			return unblock
		}
		first := openAsync(t.Context(), m, "owner", id, 0)
		oldInput := <-inputs
		unblockOld := blockClose(oldInput)
		close(finish)
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		openAsync(t.Context(), m, "owner", id, 1)
		synctest.Wait()
		if len(inputs) != 0 {
			t.Error("next run began while the previous input was closing")
		}
		unblockOld()
		newInput := <-inputs
		recorder := httptest.NewRecorder()
		m.serveInput(recorder, httptest.NewRequest(http.MethodHead, oldInput, nil))
		if recorder.Code != http.StatusNotFound || oldInput == newInput {
			t.Errorf("old input status = %d, reused URL = %t", recorder.Code, oldInput == newInput)
		}
		unblockNew := blockClose(newInput)
		closed := make(chan error, 1)
		go func() { closed <- m.Close() }()
		synctest.Wait()
		if len(closed) != 0 {
			t.Error("Close returned while input was closing")
		}
		unblockNew()
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
	})
}

func TestSchedulerDiscardsSupersededRunResult(t *testing.T) {
	returnError, started := make(chan struct{}), make(chan context.Context, 1)
	var runs atomic.Int32
	m := newFakeManager(t, Config{}, runtimeDeps{
		run: func(ctx context.Context, spec runSpec) error {
			if runs.Add(1) == 1 {
				started <- ctx
				select {
				case <-returnError:
					return ErrIndex
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return emitFakeSegment(spec, spec.Start)
		},
	})
	id := mustCreateJob(t, m, "owner", "item")
	done := openAsync(t.Context(), m, "owner", id, 0)
	runCtx := <-started
	m.mu.Lock()
	close(returnError)
	<-runCtx.Done()
	m.preemptRunLocked(m.jobs[id])
	m.mu.Unlock()
	if err := <-done; err != nil || runs.Load() != 2 {
		t.Fatalf("live demand err = %v, runs = %d, want success from replacement", err, runs.Load())
	}
}

func TestSchedulerPreemptsOnSeekAndLossOfDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		firstRun := make(chan context.Context, 1)
		staleWriter := make(chan error, 1)
		seek := make(chan int, 1)
		atBoundary, release := make(chan struct{}), make(chan struct{})
		m := newFakeManager(t, Config{}, runtimeDeps{
			preemptDelay: defaultPreemptDelay, parkDelay: 30 * time.Second,
			run: func(ctx context.Context, spec runSpec) error {
				switch spec.Start {
				case 0:
					firstRun <- ctx
					<-ctx.Done()
					writer, err := spec.Writer(spec.Start)
					if writer != nil {
						writer.abort()
					}
					staleWriter <- err
					return ctx.Err()
				case 1:
					close(atBoundary)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
				default:
					seek <- spec.Start
				}
				return emitFakeSegment(spec, spec.Start)
			},
		})
		id := mustCreateJob(t, m, "owner", "item")
		ctx, cancel := context.WithCancel(t.Context())
		waiter := openAsync(ctx, m, "owner", id, 0)
		runCtx := <-firstRun
		seeking := openAsync(t.Context(), m, "owner", id, 12)
		time.Sleep(2 * defaultPreemptDelay)
		if runCtx.Err() != nil {
			t.Fatal("seek preempted an active in-window waiter")
		}
		cancel()
		if err := <-waiter; !errors.Is(err, context.Canceled) {
			t.Fatalf("original waiter err = %v, want cancellation", err)
		}
		if err := <-staleWriter; !errors.Is(err, context.Canceled) {
			t.Fatalf("obsolete writer err = %v, want cancellation", err)
		}
		if start, err := <-seek, <-seeking; start != 12 || err != nil {
			t.Fatalf("seek started at %d and returned %v", start, err)
		}

		abandonCtx, abandon := context.WithCancel(t.Context())
		abandoned := openAsync(abandonCtx, m, "owner", id, 1)
		<-atBoundary
		abandon()
		if err := <-abandoned; !errors.Is(err, context.Canceled) {
			t.Fatalf("abandoned waiter err = %v, want cancellation", err)
		}
		close(release)
		time.Sleep(2 * defaultPreemptDelay)
		synctest.Wait()
		if m.HasActiveWork() {
			t.Fatal("unserved run parked after its only demand canceled")
		}
	})
}

func TestSchedulerStopCancelsExistingDemandBeforeReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		var attempts atomic.Int32
		m := newFakeManager(t, Config{}, runtimeDeps{
			run: func(ctx context.Context, spec runSpec) error {
				if attempts.Add(1) == 1 {
					close(started)
					<-ctx.Done()
					return ctx.Err()
				}
				return emitFakeSegment(spec, spec.Start)
			},
		})
		id := mustCreateJob(t, m, "owner", "item")
		waiter := openAsync(t.Context(), m, "owner", id, 0)
		<-started
		m.StopEncoding("owner", id)
		synctest.Wait()
		next := mustCreateJob(t, m, "owner", "item")
		m.LinkReplacement("owner", id, next)
		if err := <-waiter; !errors.Is(err, context.Canceled) || attempts.Load() != 1 {
			t.Errorf("pre-stop demand err = %v, runs = %d, want cancellation without restart", err, attempts.Load())
		}
		if m.OwnsItem("owner", id, "item") || !m.OwnsItem("owner", next, "item") {
			t.Fatal("linking after the stop did not retire only the previous encoding")
		}
	})
}

func TestSchedulerTransientRecoveryBoundsAndTerminalErrors(t *testing.T) {
	t.Run("transient cooldown and recovery", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var attempts atomic.Int32
			m := newFakeManager(t, Config{}, runtimeDeps{
				retryBackoff: defaultRetryBackoff,
				run: func(ctx context.Context, spec runSpec) error {
					if attempts.Add(1) <= retryCooldownThreshold {
						return ErrWorker
					}
					return emitFakeSegment(spec, spec.Start)
				},
			})
			id := mustCreateJob(t, m, "owner", "item")
			for failure := range retryCooldownThreshold {
				if _, _, err := m.Open(t.Context(), "owner", id, 0); !errors.Is(err, ErrWorker) {
					t.Fatalf("failure %d = %v, want ErrWorker", failure+1, err)
				}
			}
			recovery := openAsync(t.Context(), m, "owner", id, 0)
			time.Sleep(maxRetryBackoff - time.Millisecond)
			synctest.Wait()
			if len(recovery) != 0 || attempts.Load() != retryCooldownThreshold {
				t.Errorf("demand completed before cooldown, attempts = %d", attempts.Load())
			}
			time.Sleep(time.Millisecond)
			if err := <-recovery; err != nil || attempts.Load() != retryCooldownThreshold+1 {
				t.Fatalf("after cooldown err = %v, attempts = %d, want recovery", err, attempts.Load())
			}
		})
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
				m.StopEncoding("owner", id)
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
	m := &Manager{inputs: map[string]*runClaim{"k": {job: &job{source: source}, ctx: t.Context()}}}
	rec := httptest.NewRecorder()
	m.serveInput(rec, httptest.NewRequest(http.MethodGet, "/input/k", nil))
	if rec.Code != http.StatusOK || int64(rec.Body.Len()) != total || len(lengths) != 3 || lengths[0] != 1<<20 || lengths[1] != 2<<20 || lengths[2] != 512 || overlapped.Load() || active.Load() != 0 {
		t.Fatalf("status=%d bytes=%d lengths=%v overlap=%v active=%d", rec.Code, rec.Body.Len(), lengths, overlapped.Load(), active.Load())
	}
}

type closeFunc func() error

func (f closeFunc) Close() error { return f() }
