package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
)

type audioBindingStore struct {
	*MemoryStore
	loaded chan struct{}
}

func (s *audioBindingStore) LoadDefaultUpstreamRuntime(ctx context.Context) (*UpstreamRuntime, error) {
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

// A rotation between the preliminary check and the origin request must not let
// the old binding fetch with the new credential. Audio keeps rotation behavior
// (TestAudioSourceAllowsCredentialRotation).
func TestSubtitleSourceRejectsRotationBetweenCheckAndRequest(t *testing.T) {
	var attempts atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("ETag", `"source-one"`)
		http.ServeContent(w, r, "media", time.Time{}, strings.NewReader("01234567"))
	}))
	defer backend.Close()
	store := &rotatingStore{MemoryStore: NewMemoryStore()}
	configureTestUpstream(store.MemoryStore, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	s := NewServer(Config{}, store)
	media := transcode.MediaSource{ID: "source", Size: 8, DirectStreamURL: "/Videos/item/original.mkv?api_key=backend-token"}
	access := s.newAudioSourceAccess(proxyRewriter{session: testSession(), upstream: store.snapshot(t), clientToken: "gateway-token", publicBase: "http://gateway/emby", serverID: s.cfg.GatewayServerID}, "item", media)
	access.bound = true
	if !access.validSubtitle(context.Background()) {
		t.Fatal("preliminary check rejected a current binding")
	}
	store.rotate("rotated-token", "next-generation")
	if _, _, err := access.openBound(context.Background(), 0, 4); !errors.Is(err, transcode.ErrSource) || attempts.Load() != 0 {
		t.Fatalf("rotated binding performed origin work: %v after %d attempts", err, attempts.Load())
	}
	// A fresh binding fetches normally, so the denial is not sticky.
	store.rotate("rotated-token", "next-generation")
	fresh := s.newAudioSourceAccess(proxyRewriter{session: testSession(), upstream: store.snapshot(t), clientToken: "gateway-token", publicBase: "http://gateway/emby", serverID: s.cfg.GatewayServerID}, "item", media)
	fresh.bound = true
	body, _, err := fresh.openBound(context.Background(), 2, 4)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(body)
	_ = body.Close()
	if string(data) != "2345" {
		t.Fatalf("fresh binding read %q", data)
	}
}

// rotatingStore commits a credential rotation at a controlled point.
type rotatingStore struct {
	*MemoryStore
	mu sync.Mutex
}

func (s *rotatingStore) rotate(token, generation string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.MemoryStore.UpstreamSources["source"]
	current.BackendToken, current.AuthGenerationID = token, generation
	current.ClientIdentity.DeviceID = "rotated-device"
	now := time.Now().UTC()
	current.TokenUpdatedAt, current.LastLoginAt = &now, &now
	s.MemoryStore.mu.Lock()
	s.MemoryStore.UpstreamSources["source"] = current
	s.MemoryStore.mu.Unlock()
}

func (s *rotatingStore) snapshot(t *testing.T) upstreamRequestSnapshot {
	t.Helper()
	runtime, err := s.MemoryStore.LoadDefaultUpstreamRuntime(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	upstream, err := upstreamRequestSnapshotFromRuntime(runtime)
	if err != nil {
		t.Fatal(err)
	}
	return upstream
}
