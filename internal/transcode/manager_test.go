package transcode

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestCopyInputChunkSourceOpenFailure(t *testing.T) {
	t.Parallel()
	source := Source{Open: func(context.Context, int64, int64) (io.ReadCloser, context.Context, error) {
		return nil, nil, ErrSource
	}}
	for name, sendHeaders := range map[string]bool{"initial": true, "later": false} {
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			status, body := http.StatusBadGateway, "media source unavailable\n"
			var wantAbort error
			if !sendHeaders {
				recorder.WriteHeader(http.StatusPartialContent)
				recorder.WriteString("media")
				status, body, wantAbort = http.StatusPartialContent, "media", http.ErrAbortHandler
			}
			defer func() {
				abort := recover()
				if abort != wantAbort || recorder.Code != status || recorder.Body.String() != body {
					t.Fatalf("abort = %v, response = %d %q, want %v, %d %q", abort, recorder.Code, recorder.Body.String(), wantAbort, status, body)
				}
			}()
			if copyInputChunk(recorder, t.Context(), source, 1, 1, sendHeaders, 1, 2, true) {
				t.Error("copied chunk after source open failed")
			}
		})
	}
}

func TestServeInputInterruptsBlockedWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		copyCtx, cancel := context.WithCancel(t.Context())
		const media = "RIFF,\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00" +
			"\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x08\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"
		writer := &inputCopyProbe{ResponseWriter: httptest.NewRecorder(), interrupted: make(chan struct{}), finish: make(chan struct{})}
		source := Source{Media: MediaSource{Size: int64(len(media))}, Open: func(context.Context, int64, int64) (io.ReadCloser, context.Context, error) {
			return sectionCloser{strings.NewReader(media), writer}, copyCtx, nil
		}}
		manager := &Manager{inputs: map[string]*runClaim{"key": {job: &job{source: source}, ctx: t.Context()}}}
		outcome := make(chan any, 1)
		go func() {
			defer func() { outcome <- recover() }()
			manager.serveInput(writer, httptest.NewRequest(http.MethodGet, "/input/key", nil))
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		if !writer.wrote || writer.closes != 0 {
			t.Errorf("write attempted = %t, closes during writer cleanup = %d", writer.wrote, writer.closes)
		}
		if !writer.expired {
			t.Error("source cancellation did not set a write deadline")
			close(writer.interrupted)
		}
		close(writer.finish)
		if abort := <-outcome; abort != http.ErrAbortHandler || writer.closes != 1 {
			t.Fatalf("outcome = %v, closes = %d, want abort and one close", abort, writer.closes)
		}
	})
}

type inputCopyProbe struct {
	http.ResponseWriter
	interrupted, finish chan struct{}
	wrote, expired      bool
	closes              int
}

func (w *inputCopyProbe) Write([]byte) (int, error) {
	w.wrote = true
	<-w.interrupted
	return 0, context.DeadlineExceeded
}

func (w *inputCopyProbe) SetWriteDeadline(time.Time) error {
	w.expired = true
	close(w.interrupted)
	<-w.finish
	return nil
}

func (w *inputCopyProbe) Close() error {
	w.closes++
	return nil
}

func TestManagerDemandSeekAndIsolation(t *testing.T) {
	path := ffmpegFixture(t, "mkv")
	source := fileSource(t, path, "mkv", 40*TicksPerSecond)
	plan, err := Choose(source.Media, Request{Profile: testProfile("2")})
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(context.Background(), Config{CacheDir: t.TempDir(), Workers: 2, CacheBytes: 32 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	id, err := m.Create(Identity{Owner: "owner", ItemID: "item"}, source, *plan, 0)
	if err != nil {
		t.Fatal(err)
	}
	if m.HasActiveWork() {
		t.Fatal("metadata registered work")
	}
	if !m.OwnsItem("owner", id, "item") || m.OwnsItem("other", id, "item") || m.OwnsItem("owner", id, "other") {
		t.Fatal("incorrect ownership")
	}
	manifest, err := m.Manifest(context.Background(), "owner", id)
	if err != nil || !strings.Contains(manifest, "#EXT-X-ENDLIST") {
		t.Fatalf("manifest: %v %s", err, manifest)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, n, e := m.Open(context.Background(), "owner", id, 0)
			if e != nil {
				t.Error(e)
				return
			}
			defer f.Close()
			count, e := io.Copy(io.Discard, f)
			if e != nil || count != n {
				t.Errorf("incomplete media: %d/%d %v", count, n, e)
			}
		}()
	}
	wg.Wait()
	for _, index := range []int{7, 1, 5} {
		f, n, e := m.Open(context.Background(), "owner", id, index)
		if e != nil {
			t.Fatalf("seek %d: %v", index, e)
		}
		if n == 0 {
			t.Fatal("empty segment")
		}
		_ = f.Close()
	}
	if _, _, err = m.Open(context.Background(), "other", id, 0); !errors.Is(err, ErrNotFound) {
		t.Fatal("cross-user segment available")
	}
	if m.End("other", id) {
		t.Fatal("cross-user stop")
	}
	m.StopEncoding("owner", id)
	f, _, err := m.Open(context.Background(), "owner", id, 0)
	if err != nil {
		t.Fatal("stop encoding invalidated cached playback", err)
	}
	_ = f.Close()
	next, err := m.Create(Identity{Owner: "owner", ItemID: "item"}, source, *plan, 0)
	if err != nil {
		t.Fatal(err)
	}
	m.LinkReplacement("owner", id, next)
	if !m.OwnsItem("owner", id, "item") {
		t.Fatal("linking retired an encoding that resumed after a stop")
	}
	m.StopEncoding("owner", id)
	if m.OwnsItem("owner", id, "item") || !m.OwnsItem("owner", next, "item") {
		t.Fatal("replacement ownership did not transition")
	}
	m.mu.Lock()
	samePlayback := m.jobs[next].playbackID == id
	m.mu.Unlock()
	if !samePlayback {
		t.Fatal("audio change created another logical playback")
	}

	final, err := m.Create(Identity{Owner: "owner", ItemID: "item"}, source, *plan, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !m.StopEncoding("owner", next) || !m.OwnsItem("owner", next, "item") {
		t.Fatal("stop before replacement removed the current encoding")
	}
	m.LinkReplacement("owner", next, final)
	if _, err := m.Manifest(t.Context(), "owner", next); !errors.Is(err, ErrNotFound) {
		t.Fatalf("late manifest after linking a stopped encoding = %v, want ErrNotFound", err)
	}
	m.mu.Lock()
	samePlayback = m.jobs[final].playbackID == id
	m.mu.Unlock()
	if !samePlayback {
		t.Fatal("stop before replacement lost the logical playback")
	}
	if !m.End("owner", final) {
		t.Fatal("stop did not find playback")
	}
	if _, _, err = m.Open(context.Background(), "owner", final, 0); !errors.Is(err, ErrNotFound) {
		t.Fatal("ended playback remained available")
	}
}

func TestManagerCanceledWaiterAndCacheRecovery(t *testing.T) {
	path := ffmpegFixture(t, "mkv")
	source := fileSource(t, path, "mkv", 40*TicksPerSecond)
	plan, _ := Choose(source.Media, Request{Profile: testProfile("6")})
	m, err := New(context.Background(), Config{CacheDir: t.TempDir(), Workers: 1, CacheBytes: 16 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	id, err := m.Create(Identity{Owner: "owner", ItemID: "item"}, source, *plan, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err = m.Open(ctx, "owner", id, 0); err == nil {
		t.Fatal("canceled request succeeded")
	}
	f, _, err := m.Open(context.Background(), "owner", id, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	// Eviction affects physical artifacts, not the seekable VOD timeline.
	m.cache.dropPrefix(id + "/")
	f, _, err = m.Open(context.Background(), "owner", id, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	m.publishObservation()
	observation := m.Snapshot()
	if len(observation.Jobs) != 1 || observation.Jobs[0].AudioOutputChannels != 6 {
		t.Fatalf("observation: %+v", observation)
	}
	position := 12 * TicksPerSecond
	m.NotePlayback("owner", id, &position, nil)
	old := observation.Jobs[0].PositionTicks
	m.publishObservation()
	if old != nil {
		t.Fatal("old observation mutated")
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- m.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker shutdown did not join")
	}
}
