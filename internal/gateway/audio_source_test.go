package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/subtitles"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
	"github.com/xxxbrian/emby-auth-gateway/internal/webcontext"
)

type audioBindingStore struct {
	*MemoryStore
	loaded chan struct{}
}

func (s *audioBindingStore) LoadDefaultUpstreamRuntime(ctx context.Context) (*domain.UpstreamRuntime, error) {
	select {
	case s.loaded <- struct{}{}:
	default:
	}
	return s.MemoryStore.LoadDefaultUpstreamRuntime(ctx)
}

func TestAudioSourceRejectsIncompatibleBinding(t *testing.T) {
	var requests atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.ServeContent(w, r, "media", time.Time{}, strings.NewReader("01234567"))
	}))
	defer backend.Close()
	store := &audioBindingStore{MemoryStore: NewMemoryStore(), loaded: make(chan struct{}, 10)}
	configureTestUpstream(store.MemoryStore, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	s := NewServer(Config{}, store)
	source := testAudioSource(s, backend.URL)
	store.mu.Lock()
	changed := store.UpstreamSources["source"]
	changed.ServerID = "different-server"
	store.UpstreamSources["source"] = changed
	store.mu.Unlock()
	body, _, err := source.Open(t.Context(), 0, 4)
	if body != nil {
		_ = body.Close()
	}
	if !errors.Is(err, transcode.ErrSource) || len(store.loaded) == 0 {
		t.Fatalf("source change = %v, binding loads = %d", err, len(store.loaded))
	}
	if requests.Load() != 0 || s.ActiveMediaCopies() != 0 {
		t.Fatal("stale source I/O or gate ownership remained")
	}
}

func TestAudioSourceAllowsCredentialRotation(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Emby-Token") != "rotated-token" || r.URL.Query().Get("api_key") != "rotated-token" {
			http.Error(w, "wrong credential", http.StatusUnauthorized)
			return
		}
		http.ServeContent(w, r, "media", time.Time{}, strings.NewReader("01234567"))
	}))
	defer backend.Close()
	store := NewMemoryStore()
	configureTestUpstream(store, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	s := NewServer(Config{}, store)
	source := testAudioSource(s, backend.URL)
	current := store.UpstreamSources["source"]
	current.BackendToken = "rotated-token"
	current.AuthGenerationID = "next-generation"
	current.ClientIdentity.DeviceID = "rotated-device"
	store.UpstreamSources["source"] = current
	body, _, err := source.Open(context.Background(), 2, 4)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil || string(data) != "2345" {
		t.Fatalf("rotated source %q %v", data, err)
	}
}

func testAudioSource(s *Server, origin string) transcode.Source {
	ex := s.testExchange(nil, httptest.NewRequest(http.MethodGet, "http://gateway/emby", nil), "/", testSession())
	ex.upstream, ex.clientToken = testUpstreamSnapshot(origin+"/emby"), "gateway-token"
	return s.audioSource(ex, "item", transcode.MediaSource{ID: "source", Size: 8, DirectStreamURL: "/Videos/item/original.mkv?api_key=backend-token"})
}

func TestWebAudioSourceDoesNotCaptureChunks(t *testing.T) {
	payload := strings.Repeat("0123456789abcdef", 8<<10)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"strong-v1"`)
		http.ServeContent(w, r, "media.mkv", time.Time{}, strings.NewReader(payload))
	}))
	defer backend.Close()
	store := NewMemoryStore()
	configureTestUpstream(store, backend.URL+"/emby")
	session := testSession()
	session.Client = "Emby Web"
	store.Sessions[session.GatewayTokenHash] = session
	dir := t.TempDir()
	mgr, err := subtitles.New(subtitles.Config{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Close() }()
	marker, err := webcontext.New()
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	marker.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html></html>")
	})).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://gateway/emby/web/", nil))
	s := NewServer(Config{Subtitles: mgr, WebContext: marker, WebSubtitlesEnabled: true}, store)
	req := httptest.NewRequest(http.MethodPost, "http://gateway/emby/Items/item/PlaybackInfo", nil)
	for _, c := range w.Result().Cookies() {
		if c.Name == webcontext.CookieName {
			req.AddCookie(c)
		}
	}
	ex := s.testExchange(nil, req, "/Items/item/PlaybackInfo", session)
	ex.upstream, ex.clientToken = testUpstreamSnapshot(backend.URL+"/emby"), "gateway-token"
	source := s.audioSource(ex, "item", transcode.MediaSource{ID: "source", Size: int64(len(payload)), DirectStreamURL: "/Videos/item/original.mkv?api_key=backend-token"})
	body, _, err := source.Open(context.Background(), 0, int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(body)
	if closeErr := body.Close(); err != nil || closeErr != nil || string(got) != payload || s.ActiveMediaCopies() != 0 {
		t.Fatalf("read=%d err=%v close=%v copies=%d", len(got), err, closeErr, s.ActiveMediaCopies())
	}
	// Web audio playback used to duplicate every consumed page into a source
	// cache. It must now read the upstream body only.
	if _, err := os.Stat(filepath.Join(dir, "eag-source-cache-v1")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected source capture dir: %v", err)
	}
	if snap := mgr.Snapshot(); snap.CacheBytes != 0 || len(snap.Jobs) != 0 {
		t.Fatalf("audio playback created subtitle work: %+v", snap)
	}
}
