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

func TestCanceledGenerationCannotPublish(t *testing.T) {
	c := newTestCache(t, 1<<20)
	w, err := c.begin("job/0")
	requireError(t, err, nil)
	requireError(t, func() error { _, e := w.Write([]byte("segment")); return e }(), nil)
	if err = w.commit(func() bool { return false }); err == nil || c.has("job/0") {
		t.Fatal("canceled generation published a visible segment")
	}
}

func TestOpenAudioCacheClearsLegacySegments(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{".gateway-audio-cache": "gateway-audio-cache-v1\n", ".lock": "lock", "segments/part-1.m4s": "finalized", "segments/part-2": "staging"} {
		requireError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0700), nil)
		requireError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0600), nil)
	}
	lock, err := os.Stat(filepath.Join(dir, ".lock"))
	requireError(t, err, nil)
	c, err := openAudioCache(dir, 1<<20)
	requireError(t, err, nil)
	defer func() { _ = c.Close() }()
	if used, _, _, _, _, _ := c.stats(); used != 0 || c.has("segments/part-1.m4s") || c.has("segments/part-2") {
		t.Fatalf("legacy entries counted or addressable: used=%d", used)
	}
	requireError(t, c.store("job/0", []byte("fresh")), nil)
	lease, err := c.open("job/0")
	requireError(t, err, nil)
	body, _ := io.ReadAll(lease)
	requireError(t, lease.Close(), nil)
	if string(body) != "fresh" {
		t.Fatalf("served %q", body)
	}
	fresh, err := os.ReadDir(filepath.Join(dir, "segments-v2"))
	requireError(t, err, nil)
	if _, err := os.Stat(filepath.Join(dir, "segments")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleared legacy child remained: %v", err)
	}
	if len(fresh) < 2 {
		t.Fatalf("fresh entries = %v, want at least 2", fresh)
	}
	if after, err := os.Stat(filepath.Join(dir, ".lock")); err != nil || !os.SameFile(lock, after) {
		t.Fatalf("lock inode not preserved: %v", err)
	}
}

func TestOpenAudioCacheRemovesLegacySegments(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "segments")
	requireError(t, os.MkdirAll(legacy, 0700), nil)
	// The 0.13.x writer staged os.CreateTemp("part-") and renamed the file to
	// part-*.m4s on commit, so those two shapes are the only owned artifacts.
	owned := []string{"part-1234", "part-5678.m4s"}
	for _, name := range owned {
		requireError(t, os.WriteFile(filepath.Join(legacy, name), []byte(name), 0600), nil)
	}
	unrelated := map[string]string{
		"notes.txt": "keep", "import.m4s": "keep", "part-.m4s": "keep", "part-1234.m4s.tmp": "keep",
		"part-1234.m4s.old": "keep", "segments": "keep", "PART-1.m4s": "keep",
	}
	for name, body := range unrelated {
		requireError(t, os.MkdirAll(filepath.Dir(filepath.Join(legacy, name)), 0700), nil)
		requireError(t, os.WriteFile(filepath.Join(legacy, name), []byte(body), 0600), nil)
	}
	requireError(t, os.MkdirAll(filepath.Join(legacy, "job"), 0700), nil)
	target := filepath.Join(t.TempDir(), "target.m4s")
	requireError(t, os.WriteFile(target, []byte("target"), 0600), nil)
	requireError(t, os.Symlink(target, filepath.Join(legacy, "part-9999.m4s")), nil)
	// An unrelated link inside the child must survive too.
	requireError(t, os.Symlink(target, filepath.Join(legacy, "latest.m4s")), nil)
	for name, body := range map[string]string{".gateway-audio-cache": "gateway-audio-cache-v1\n", ".lock": "lock"} {
		requireError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0600), nil)
	}
	lock, err := os.Stat(filepath.Join(dir, ".lock"))
	requireError(t, err, nil)

	c, err := openAudioCache(dir, 1<<20)
	requireError(t, err, nil)
	if used, reserved, pinned, _, _, _ := c.stats(); used != 0 || reserved != 0 || pinned != 0 {
		t.Fatalf("legacy bytes charged: used=%d reserved=%d pinned=%d", used, reserved, pinned)
	}
	for _, name := range owned {
		if _, err := os.Lstat(filepath.Join(legacy, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("owned %s survived cleanup: %v", name, err)
		}
	}
	for name, want := range unrelated {
		got, err := os.ReadFile(filepath.Join(legacy, name))
		if err != nil || string(got) != want {
			t.Fatalf("unrelated %s = %q, %v; want %q", name, got, err, want)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(legacy, "job")); err != nil || len(entries) != 0 {
		t.Fatalf("unrelated job dir = %v, %v", entries, err)
	}
	for _, name := range []string{target, filepath.Join(legacy, "latest.m4s")} {
		if got, err := os.ReadFile(name); err != nil || string(got) != "target" {
			t.Fatalf("link %s target modified: %q %v", name, got, err)
		}
	}
	if after, err := os.Stat(filepath.Join(dir, ".lock")); err != nil || !os.SameFile(lock, after) {
		t.Fatalf("lock inode not preserved: %v", err)
	}
	requireError(t, c.Close(), nil)

	// Cleanup is repeatable: a second boot with the same directory is a no-op
	// and keeps the same lock inode.
	before, err := os.ReadDir(legacy)
	requireError(t, err, nil)
	again, err := openAudioCache(dir, 1<<20)
	requireError(t, err, nil)
	after, err := os.ReadDir(legacy)
	requireError(t, err, nil)
	requireError(t, again.Close(), nil)
	if len(after) != len(before) {
		t.Fatalf("restart cleanup removed %d further entries", len(before)-len(after))
	}
	if st, err := os.Stat(filepath.Join(dir, ".lock")); err != nil || !os.SameFile(lock, st) {
		t.Fatalf("lock inode not preserved across restart: %v", err)
	}
}

func TestOpenAudioCacheKeepsUnrecognizedLegacyData(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{".gateway-audio-cache": "gateway-audio-cache-v1\n", "segments/import.m4s": "keep"} {
		requireError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0700), nil)
		requireError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0600), nil)
	}
	c, err := openAudioCache(dir, 1<<20)
	requireError(t, err, nil)
	requireError(t, c.Close(), nil)
	if got, err := os.ReadFile(filepath.Join(dir, "segments", "import.m4s")); err != nil || string(got) != "keep" {
		t.Fatalf("unrecognized legacy media removed: %q %v", got, err)
	}
}

func TestManagerUpgradeClearsLegacySegments(t *testing.T) {
	dir := t.TempDir()
	requireError(t, os.WriteFile(filepath.Join(dir, ".gateway-audio-cache"), []byte("gateway-audio-cache-v1\n"), 0600), nil)
	legacy := filepath.Join(dir, "segments")
	requireError(t, os.MkdirAll(legacy, 0700), nil)
	for _, name := range []string{"part-1", "part-2.m4s"} {
		requireError(t, os.WriteFile(filepath.Join(legacy, name), []byte(name), 0600), nil)
	}
	for range 2 {
		m, err := New(t.Context(), Config{CacheDir: dir, Workers: 1, CacheBytes: 32 << 20})
		requireError(t, err, nil)
		if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("legacy segments remained after start: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "segments-v2", ".cache-data")); err != nil {
			t.Fatalf("active cache missing: %v", err)
		}
		requireError(t, m.Close(), nil)
	}
}
