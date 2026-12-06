package transcode

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	id = next
	if !m.End("owner", id) {
		t.Fatal("stop did not find playback")
	}
	if _, _, err = m.Open(context.Background(), "owner", id, 0); !errors.Is(err, ErrNotFound) {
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
	segments := filepath.Join(m.cfg.CacheDir, "segments-v2")
	entries, err := os.ReadDir(segments)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".") {
			if err = os.Remove(filepath.Join(segments, entry.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A segment whose file vanished is retired, so the request ends at its own
	// deadline instead of spinning, and a later demand regenerates it.
	short, cancelShort := context.WithTimeout(context.Background(), 15*time.Millisecond)
	_, _, err = m.Open(short, "owner", id, 0)
	cancelShort()
	if !errors.Is(err, context.DeadlineExceeded) || m.cache.has(id+"/0") {
		t.Fatalf("vanished segment: %v cached=%v", err, m.cache.has(id+"/0"))
	}
	if f, _, err = m.Open(context.Background(), "owner", id, 0); err != nil {
		t.Fatalf("segment was not regenerated: %v", err)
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

func TestServeInputRejectsMalformedRanges(t *testing.T) {
	t.Parallel()
	const media = "0123456789abcdefghijklmnopqrstuvwxyz"
	failOpen := func(context.Context, int64, int64) (io.ReadCloser, context.Context, error) {
		return nil, nil, errors.New("ranges that cannot parse must not open the source")
	}
	serve := func(manager *Manager, header string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/input/key", nil)
		req.Header.Set("Range", header)
		recorder := httptest.NewRecorder()
		manager.serveInput(recorder, req)
		return recorder
	}
	// Malformed ranges are rejected without opening the media source at all.
	claim := func(open func(context.Context, int64, int64) (io.ReadCloser, context.Context, error)) *Manager {
		return &Manager{inputs: map[string]*runClaim{"key": {job: &job{source: Source{Media: MediaSource{Size: int64(len(media))}, Open: open}}, ctx: t.Context()}}}
	}
	for _, header := range []string{"bytes=abc-50", "bytes=10-xyz", "bytes=10-20-30", "bytes=30-10"} {
		if recorder := serve(claim(failOpen), header); recorder.Code != http.StatusRequestedRangeNotSatisfiable {
			t.Fatalf("Range %q: status = %d, want %d", header, recorder.Code, http.StatusRequestedRangeNotSatisfiable)
		}
	}
	// Open-ended and suffix ranges serve exactly their bytes.
	open := func(ctx context.Context, offset, length int64) (io.ReadCloser, context.Context, error) {
		return io.NopCloser(strings.NewReader(media[offset : offset+length])), ctx, nil
	}
	manager := claim(open)
	for _, test := range []struct{ header, body, contentRange string }{
		{"bytes=0-9", media[:10], "bytes 0-9/36"},
		{"bytes=-5", media[len(media)-5:], "bytes 31-35/36"},
	} {
		recorder := serve(manager, test.header)
		if recorder.Code != http.StatusPartialContent || recorder.Body.String() != test.body || recorder.Header().Get("Content-Range") != test.contentRange {
			t.Fatalf("Range %q: status %d body %q range %q", test.header, recorder.Code, recorder.Body.String(), recorder.Header().Get("Content-Range"))
		}
	}
}

// TestCanceledGenerationCannotPublish covers the gap between the run's validity
// check and catalog publication.
func TestCanceledGenerationCannotPublish(t *testing.T) {
	c := newTestCache(t, 1<<20)
	w, err := c.begin("job/0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write([]byte("segment")); err != nil {
		t.Fatal(err)
	}
	if err = w.commit(func() bool { return false }); err == nil || c.has("job/0") {
		t.Fatal("canceled generation published a visible segment")
	}
}

// TestOpenAudioCacheIgnoresLegacySegments covers upgrading a 0.13.x cache root
// after an unclean shutdown: segments/ holds the writer's finalized part-*.m4s
// and its unsuffixed staging file. Startup owns a marked sibling, so those files
// are never read, served, counted or modified.
func TestOpenAudioCacheIgnoresLegacySegments(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{".gateway-audio-cache": "gateway-audio-cache-v1\n", ".lock": "lock", "segments/part-1.m4s": "finalized", "segments/part-2": "staging"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := os.Stat(filepath.Join(dir, ".lock"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := openAudioCache(dir, 1<<20)
	if err != nil {
		t.Fatalf("legacy cache root refused: %v", err)
	}
	defer func() { _ = c.Close() }()
	if used, _, _, _, _, _ := c.stats(); used != 0 {
		t.Fatalf("legacy bytes counted: used=%d", used)
	}
	w, err := c.begin("job/0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write([]byte("fresh")); err != nil {
		t.Fatal(err)
	}
	if err = w.commit(func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	lease, err := c.open("job/0")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(lease)
	_ = lease.Close()
	if string(body) != "fresh" {
		t.Fatalf("served %q", body)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "segments-v2")); err != nil || len(entries) < 2 {
		t.Fatalf("new segment not in the marked sibling: %v %v", entries, err)
	}
	for name, want := range map[string]string{"part-1.m4s": "finalized", "part-2": "staging"} {
		if got, err := os.ReadFile(filepath.Join(dir, "segments", name)); err != nil || string(got) != want {
			t.Fatalf("legacy %s modified: %q %v", name, got, err)
		}
	}
	if after, err := os.Stat(filepath.Join(dir, ".lock")); err != nil || !os.SameFile(lock, after) {
		t.Fatal("lock inode not preserved")
	}
}
