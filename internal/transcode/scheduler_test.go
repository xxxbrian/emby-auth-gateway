package transcode

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func newFakeManager(t *testing.T, cfg Config, deps runtimeDeps) *Manager {
	t.Helper()
	cfg.Workers = max(1, cfg.Workers)
	cfg.MaxJobs = cmp.Or(cfg.MaxJobs, 8)
	cfg.CacheBytes = 16 << 20
	cfg.IdleTTL = time.Hour
	cfg.WorkTimeout = 5 * time.Second
	cuts := make([]int64, 21)
	for index := range cuts {
		cuts[index] = int64(index) * 4 * TicksPerSecond
	}
	timeline := Timeline{Cuts: cuts, Keys: cuts[:20]}
	deps.probe = func(context.Context, Source, Stream) (Timeline, error) { return timeline, nil }
	defaults := defaultRuntimeDeps(cfg)
	deps.retryBackoff = defaults.retryBackoff
	deps.maxJobsPerOwner, deps.unpreparedTTL = defaults.maxJobsPerOwner, defaults.unpreparedTTL
	m, err := startManager(t.Context(), cfg, newTestCache(t, cfg.CacheBytes), "fake", nil, deps)
	requireError(t, err, nil)
	t.Cleanup(func() { _ = m.Close() })
	requireError(t, m.server.Close(), nil)
	return m
}

func emitFakeSegment(spec runSpec, index int) error {
	if err := spec.Allow(index); err != nil {
		return err
	}
	w, err := spec.Writer(index)
	if err != nil || w == nil {
		return err
	}
	if _, err := io.WriteString(w, "fake segment"); err != nil {
		w.abort()
		return err
	}
	return spec.Commit(index, w)
}

type pausedRun struct {
	ctx    context.Context
	spec   runSpec
	result chan func() error
}

func (run pausedRun) emit() error {
	return emitFakeSegment(run.spec, run.spec.Start)
}

func newPausedManager(t *testing.T, cfg Config, deps runtimeDeps) (*Manager, <-chan pausedRun) {
	t.Helper()
	runs := make(chan pausedRun, max(1, cfg.Workers))
	deps.run = func(ctx context.Context, spec runSpec) error {
		result := make(chan func() error, 1)
		select {
		case runs <- pausedRun{ctx: ctx, spec: spec, result: result}:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case finish := <-result:
			return finish()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return newFakeManager(t, cfg, deps), runs
}

func mustCreateJob(t *testing.T, m *Manager, owner, item string) string {
	t.Helper()
	id, err := createFakeJob(m, owner, item)
	if err != nil {
		t.Fatalf("Create(%s,%s): %v", owner, item, err)
	}
	return id
}

func createFakeJob(m *Manager, owner, item string) (string, error) {
	source := Source{Open: func(context.Context, int64, int64) (io.ReadCloser, context.Context, error) {
		return nil, nil, ErrSource
	}}
	return m.Create(Identity{Owner: owner, ItemID: item}, source, Plan{Container: "mp4", AudioCodec: "copy"}, 0)
}

func openSegment(ctx context.Context, m *Manager, owner, id string, index int) (int64, error) {
	reader, size, err := m.Open(ctx, owner, id, index)
	if reader != nil {
		_ = reader.Close()
	}
	return size, err
}

func mustOpenSeg(t *testing.T, m *Manager, owner, id string, index int) {
	t.Helper()
	if size, err := openSegment(t.Context(), m, owner, id, index); err != nil || size == 0 {
		t.Fatalf("Open(%s,%d): n=%d err=%v", owner, index, size, err)
	}
}

// newTestCache opens an audio cache for the duration of the test.
func newTestCache(t *testing.T, budget int64) *catalog {
	t.Helper()
	c, err := openAudioCache(t.TempDir(), budget)
	requireError(t, err, nil)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func requireError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func TestSchedulerPerOwnerEvictionProtectsBusyAndUnpreparedTTL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const owner = "owner-a"
		m, runs := newPausedManager(t, Config{Workers: 2, MaxJobs: 4}, runtimeDeps{})
		var jobs []string
		for range 6 {
			jobs = append(jobs, mustCreateJob(t, m, owner, "item"))
			time.Sleep(time.Second)
		}
		first, prepared, unprepared := jobs[3], jobs[4], jobs[5]
		if m.OwnsItem(owner, first, "item") || !m.OwnsItem(owner, prepared, "item") || !m.OwnsItem(owner, unprepared, "item") {
			t.Fatal("owner overflow did not evict only the oldest job")
		}
		_, err := m.Manifest(t.Context(), owner, prepared)
		requireError(t, err, nil)
		time.Sleep(3 * time.Minute)
		if !m.OwnsItem(owner, prepared, "item") || m.OwnsItem(owner, unprepared, "item") {
			t.Fatal("short TTL did not retire only the unprepared job")
		}
		busy := mustCreateJob(t, m, owner, "busy")
		openAsync(t.Context(), m, owner, prepared, 0)
		openAsync(t.Context(), m, owner, busy, 0)
		synctest.Wait()
		if len(runs) != 2 {
			t.Fatal("owner jobs did not occupy both workers")
		}
		_, err = createFakeJob(m, owner, "overflow")
		requireError(t, err, ErrCapacity)
		mustCreateJob(t, m, "owner-b", "peer")
	})
}

func openAsync(ctx context.Context, m *Manager, owner, id string, index int) <-chan error {
	ch := make(chan error, 1)
	go func() {
		_, err := openSegment(ctx, m, owner, id, index)
		ch <- err
	}()
	return ch
}

func TestSchedulerEndedQueuedJobsDoNotExhaustCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, runs := newPausedManager(t, Config{MaxJobs: 3}, runtimeDeps{})
		waitBlocker := openAsync(t.Context(), m, "blocker", mustCreateJob(t, m, "blocker", "item"), 0)
		blocker := <-runs
		for range 6 {
			id := mustCreateJob(t, m, "churn", "item")
			done := openAsync(t.Context(), m, "churn", id, 0)
			synctest.Wait()
			if !m.jobs[id].queued || !m.End("churn", id) {
				t.Fatal("churn job was not queued and ended")
			}
			requireError(t, <-done, ErrNotFound)
		}
		blocker.result <- blocker.emit
		requireError(t, <-waitBlocker, nil)
		live := mustCreateJob(t, m, "live", "item")
		ready := openAsync(t.Context(), m, "live", live, 0)
		producer := <-runs
		producer.result <- producer.emit
		requireError(t, <-ready, nil)
		mustOpenSeg(t, m, "live", live, 0)
	})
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
		mustOpenSeg(t, m, "owner", ownerJob, 0)
		synctest.Wait()
		if m.cache.has(ownerJob + "/4") {
			t.Error("produced past lookahead without new demand")
		}
		mustOpenSeg(t, m, "owner", ownerJob, 4)
		if runs := m.jobs[ownerJob].runs; runs != 1 {
			t.Fatalf("adjacent demand used %d runs, want 1", runs)
		}
		ownerDone := openAsync(t.Context(), m, "owner", ownerJob, 5)
		peerDone := openAsync(t.Context(), m, "peer", peerJob, 0)
		synctest.Wait()
		close(boundary)
		requireError(t, <-peerDone, nil)
		requireError(t, <-ownerDone, nil)
		synctest.Wait()
		if runs := m.jobs[ownerJob].runs; runs != 2 {
			t.Fatalf("contested boundary used %d owner runs, want yield and resume", runs)
		}
	})
}

func TestSchedulerJoinsInputBeforeNextRunAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, runs := newPausedManager(t, Config{}, runtimeDeps{})
		closing, release := make(chan struct{}, 1), make(chan struct{})
		t.Cleanup(func() { close(release) })
		source := Source{Media: MediaSource{Size: 1}, Open: func(ctx context.Context, _, _ int64) (io.ReadCloser, context.Context, error) {
			return sectionCloser{strings.NewReader("x"), closeFunc(func() error {
				closing <- struct{}{}
				<-release
				return nil
			})}, ctx, nil
		}}
		id, err := m.Create(Identity{Owner: "owner", ItemID: "item"}, source, Plan{Container: "mp4", AudioCodec: "copy"}, 0)
		requireError(t, err, nil)
		blockClose := func(input string) {
			go m.serveInput(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, input, nil))
			<-closing
		}
		first := openAsync(t.Context(), m, "owner", id, 0)
		oldRun := <-runs
		oldInput := oldRun.spec.Input
		blockClose(oldInput)
		oldRun.result <- oldRun.emit
		requireError(t, <-first, nil)
		openAsync(t.Context(), m, "owner", id, 1)
		synctest.Wait()
		if len(runs) != 0 {
			t.Error("next run began while the previous input was closing")
		}
		release <- struct{}{}
		newInput := (<-runs).spec.Input
		recorder := httptest.NewRecorder()
		m.serveInput(recorder, httptest.NewRequest(http.MethodHead, oldInput, nil))
		if recorder.Code != http.StatusNotFound || oldInput == newInput {
			t.Errorf("old input status = %d, reused URL = %t", recorder.Code, oldInput == newInput)
		}
		blockClose(newInput)
		closed := make(chan error, 1)
		go func() { closed <- m.Close() }()
		synctest.Wait()
		if len(closed) != 0 {
			t.Error("Close returned while input was closing")
		}
		release <- struct{}{}
		requireError(t, <-closed, nil)
	})
}

func TestSchedulerDiscardsSupersededRunResult(t *testing.T) {
	m, runs := newPausedManager(t, Config{}, runtimeDeps{})
	id := mustCreateJob(t, m, "owner", "item")
	done := openAsync(t.Context(), m, "owner", id, 0)
	first := <-runs
	m.mu.Lock()
	first.result <- func() error { return ErrIndex }
	<-first.ctx.Done()
	m.preemptRunLocked(m.jobs[id])
	m.mu.Unlock()
	select {
	case replacement := <-runs:
		replacement.result <- replacement.emit
	case err := <-done:
		t.Fatalf("live demand completed with %v before the replacement run", err)
	}
	requireError(t, <-done, nil)
	m.publishObservation()
	if jobs := m.Snapshot().Jobs; len(jobs) != 1 || jobs[0].Runs != 2 {
		t.Fatalf("jobs = %+v, want one job after two runs", jobs)
	}
}

func TestSchedulerPreemptsOnSeekAndLossOfDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, runs := newPausedManager(t, Config{}, runtimeDeps{
			preemptDelay: defaultPreemptDelay, parkDelay: 30 * time.Second,
		})
		id := mustCreateJob(t, m, "owner", "item")
		ctx, cancel := context.WithCancel(t.Context())
		waiter := openAsync(ctx, m, "owner", id, 0)
		first := <-runs
		first.result <- func() error {
			<-first.ctx.Done()
			writer, err := first.spec.Writer(first.spec.Start)
			if writer != nil {
				writer.abort()
			}
			if !errors.Is(err, context.Canceled) {
				t.Errorf("obsolete writer error = %v, want cancellation", err)
			}
			return first.ctx.Err()
		}
		synctest.Wait()
		seeking := openAsync(t.Context(), m, "owner", id, 12)
		time.Sleep(2 * defaultPreemptDelay)
		if first.ctx.Err() != nil {
			t.Fatal("seek preempted an active in-window waiter")
		}
		cancel()
		requireError(t, <-waiter, context.Canceled)
		seek := <-runs
		if seek.spec.Start != 12 {
			t.Fatalf("seek started at %d, want 12", seek.spec.Start)
		}
		seek.result <- seek.emit
		requireError(t, <-seeking, nil)

		abandonCtx, abandon := context.WithCancel(t.Context())
		abandoned := openAsync(abandonCtx, m, "owner", id, 1)
		atBoundary := <-runs
		abandon()
		requireError(t, <-abandoned, context.Canceled)
		atBoundary.result <- atBoundary.emit
		time.Sleep(2 * defaultPreemptDelay)
		synctest.Wait()
		if m.HasActiveWork() {
			t.Fatal("unserved run parked after its only demand canceled")
		}
	})
}

func TestSchedulerStopCancelsExistingDemandBeforeReplacement(t *testing.T) {
	for name, index := range map[string]int{"cached": 0, "uncached": 1} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const owner, item = "owner", "item"
				m, runs := newPausedManager(t, Config{}, runtimeDeps{})
				initial, id := mustCreateJob(t, m, owner, item), mustCreateJob(t, m, owner, item)
				m.LinkReplacement(owner, initial, id)
				m.StopEncoding(owner, initial)
				ready := openAsync(t.Context(), m, owner, id, 0)
				requireError(t, (<-runs).emit(), nil)
				requireError(t, <-ready, nil)
				waiter := openAsync(t.Context(), m, owner, id, 1)
				synctest.Wait()
				if !m.StopEncoding(owner, id) || !m.OwnsItem(owner, id, item) {
					t.Fatal("stop before replacement removed the current encoding")
				}
				requireError(t, <-waiter, context.Canceled)
				synctest.Wait()
				if previous := m.jobs[id]; previous == nil || previous.runs != 1 {
					t.Fatal("pre-stop demand restarted the encoding")
				}
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				_, canceledErr := openSegment(ctx, m, owner, id, index)
				next := mustCreateJob(t, m, owner, item)
				m.LinkReplacement(owner, id, next)
				_, err := openSegment(t.Context(), m, owner, id, 0)
				requireError(t, err, ErrNotFound)
				requireError(t, canceledErr, context.Canceled)
				_, err = m.Manifest(t.Context(), owner, id)
				requireError(t, err, ErrNotFound)
				if !m.OwnsItem(owner, next, item) || m.jobs[next].playbackID != initial {
					t.Fatal("replacement lost the logical playback")
				}
			})
		})
	}
}

func TestSchedulerTransientRecoveryBoundsAndTerminalErrors(t *testing.T) {
	t.Run("transient cooldown and recovery", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var attempts atomic.Int32
			m := newFakeManager(t, Config{}, runtimeDeps{
				run: func(ctx context.Context, spec runSpec) error {
					if attempts.Add(1) <= retryCooldownThreshold {
						return ErrWorker
					}
					return emitFakeSegment(spec, spec.Start)
				},
			})
			id := mustCreateJob(t, m, "owner", "item")
			for range retryCooldownThreshold {
				_, err := openSegment(t.Context(), m, "owner", id, 0)
				requireError(t, err, ErrWorker)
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
				_, err := openSegment(t.Context(), m, "owner", id, 0)
				requireError(t, err, tc.want)
				m.StopEncoding("owner", id)
			}
			if attempts.Load() != 1 {
				t.Fatalf("deterministic failure retried: attempts=%d", attempts.Load())
			}
		})
	}
}

func TestManagerAdjacentDemandAndTransientSourceRecovery(t *testing.T) {
	source := fileSource(t, ffmpegFixture(t, "mkv"), "mkv", 40*TicksPerSecond)
	plan, err := Choose(source.Media, Request{Profile: testProfile("2")})
	requireError(t, err, nil)
	m, err := New(t.Context(), Config{CacheDir: t.TempDir(), Workers: 1, CacheBytes: 32 << 20, WorkTimeout: 10 * time.Second})
	requireError(t, err, nil)
	t.Cleanup(func() { _ = m.Close() })

	for _, scenario := range []string{"healthy", "after_source_failure"} {
		t.Run(scenario, func(t *testing.T) {
			const owner = "owner"
			var fail atomic.Bool
			input := source
			input.Open = func(ctx context.Context, offset, length int64) (io.ReadCloser, context.Context, error) {
				if fail.Load() {
					return nil, nil, ErrSource
				}
				return source.Open(ctx, offset, length)
			}
			id, err := m.Create(Identity{Owner: owner, ItemID: "item"}, input, *plan, 0)
			requireError(t, err, nil)
			t.Cleanup(func() { m.End(owner, id) })
			wantRuns := 1
			if scenario == "after_source_failure" {
				_, err := m.Manifest(t.Context(), owner, id)
				requireError(t, err, nil)
				fail.Store(true)
				if _, err := openSegment(t.Context(), m, owner, id, 0); err == nil {
					t.Fatal("expected transient failure")
				}
				fail.Store(false)
				wantRuns++
			}
			for index := range 6 {
				mustOpenSeg(t, m, owner, id, index)
			}
			m.publishObservation()
			if jobs := m.Snapshot().Jobs; len(jobs) != 1 || jobs[0].Runs != wantRuns {
				t.Fatalf("jobs after six adjacent segments = %+v, want one job with %d runs", jobs, wantRuns)
			}
		})
	}
}

func TestServeInputChunksLargeRangeAndClosesEachChunk(t *testing.T) {
	const total = int64(3<<20 + 512)
	var lengths []int64
	var active int
	source := Source{
		Media: MediaSource{Size: total},
		Open: func(ctx context.Context, _, length int64) (io.ReadCloser, context.Context, error) {
			if active != 0 {
				t.Error("opened a chunk before closing its predecessor")
			}
			active++
			lengths = append(lengths, length)
			return sectionCloser{
				Reader: strings.NewReader(strings.Repeat("a", int(length))),
				Closer: closeFunc(func() error { active--; return nil }),
			}, ctx, nil
		},
	}
	m := &Manager{inputs: map[string]*runClaim{"k": {job: &job{source: source}, ctx: t.Context()}}}
	rec := httptest.NewRecorder()
	m.serveInput(rec, httptest.NewRequest(http.MethodGet, "/input/k", nil))
	if rec.Code != http.StatusOK || int64(rec.Body.Len()) != total || !slices.Equal(lengths, []int64{1 << 20, 2 << 20, 512}) || active != 0 {
		t.Fatalf("status=%d bytes=%d lengths=%v active=%d", rec.Code, rec.Body.Len(), lengths, active)
	}
}

type closeFunc func() error

func (f closeFunc) Close() error { return f() }
