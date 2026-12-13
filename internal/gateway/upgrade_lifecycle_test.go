package gateway

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

type upgradeLifecycleHarness struct {
	host     string
	server   *Server
	upstream chan net.Conn
}

func newUpgradeLifecycleHarness(t *testing.T, ttl time.Duration) *upgradeLifecycleHarness {
	t.Helper()
	h := &upgradeLifecycleHarness{upstream: make(chan net.Conn, 1)}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/emby/System/Info" {
			w.WriteHeader(http.StatusOK)
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		if err := rw.Flush(); err != nil {
			_ = conn.Close()
			return
		}
		h.upstream <- conn
	}))
	t.Cleanup(backend.Close)
	store := testStore(backend.URL + "/emby")
	for _, token := range []string{"gateway-token", "other-gateway-token"} {
		session := testSession()
		session.GatewayTokenHash = HashToken(token)
		session.ExpiresAt = session.CreatedAt.Add(ttl)
		store.Sessions[session.GatewayTokenHash] = session
	}
	h.server = NewServer(Config{}, store)
	t.Cleanup(func() { _ = h.server.Close() })
	gw := httptest.NewServer(h.server)
	t.Cleanup(gw.Close)
	h.host = gw.Listener.Addr().String()
	return h
}

type upgradeTunnel struct {
	client, backend net.Conn
}

// Open connections sequentially so each test owns both ends of each tunnel.
func (h *upgradeLifecycleHarness) open(t *testing.T, token string) upgradeTunnel {
	t.Helper()
	conn, err := net.DialTimeout("tcp", h.host, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	request := mustRequest(t, http.MethodGet, "http://"+h.host+"/emby/embywebsocket?api_key="+token, nil)
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "websocket")
	request.Header.Set("Sec-WebSocket-Version", "13")
	request.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	if err := request.Write(conn); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), request)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake status = %d", resp.StatusCode)
	}
	backend := <-h.upstream
	t.Cleanup(func() { _ = backend.Close() })
	tunnel := upgradeTunnel{client: conn, backend: backend}
	tunnel.requirePing(t)
	return tunnel
}

func (u upgradeTunnel) requirePing(t *testing.T) {
	t.Helper()
	_ = u.backend.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := u.backend.Write([]byte{0x89, 0}); err != nil {
		t.Fatal(err)
	}
	_ = u.client.SetReadDeadline(time.Now().Add(5 * time.Second))
	var ping [2]byte
	if _, err := io.ReadFull(u.client, ping[:]); err != nil || ping != [2]byte{0x89, 0} {
		t.Fatalf("expected ping, got %x, %v", ping, err)
	}
}

func requireSocketClosed(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected closed connection, got %v", err)
	}
}

func TestWebSocketUpgradeLogoutEndsSessionTunnels(t *testing.T) {
	h := newUpgradeLifecycleHarness(t, time.Hour)
	first := h.open(t, "gateway-token")
	second := h.open(t, "gateway-token")
	peer := h.open(t, "other-gateway-token")
	resp := do(t, mustRequest(t, http.MethodPost, "http://"+h.host+"/emby/Sessions/Logout?api_key=gateway-token", nil))
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("logout status = %d", resp.StatusCode)
	}
	for _, tunnel := range []upgradeTunnel{first, second} {
		requireSocketClosed(t, tunnel.client)
		requireSocketClosed(t, tunnel.backend)
	}
	peer.requirePing(t)
}

func TestWebSocketUpgradeSessionExpiryEndsTunnel(t *testing.T) {
	h := newUpgradeLifecycleHarness(t, 2*time.Second)
	tunnel := h.open(t, "gateway-token")
	requireSocketClosed(t, tunnel.client)
	requireSocketClosed(t, tunnel.backend)
}

func TestWebSocketUpgradeServerCloseEndsTunnels(t *testing.T) {
	h := newUpgradeLifecycleHarness(t, time.Hour)
	tunnel := h.open(t, "gateway-token")
	if err := h.server.Close(); err != nil {
		t.Fatal(err)
	}
	requireSocketClosed(t, tunnel.client)
	requireSocketClosed(t, tunnel.backend)
}

func TestWebSocketUpgradeClientDisconnectClosesBackend(t *testing.T) {
	h := newUpgradeLifecycleHarness(t, time.Hour)
	tunnel := h.open(t, "gateway-token")
	if err := tunnel.client.Close(); err != nil {
		t.Fatal(err)
	}
	requireSocketClosed(t, tunnel.backend)
}

type revokeOnLookupStore struct {
	*MemoryStore
	retire func(string)
}

func (s *revokeOnLookupStore) FindSessionByTokenHash(ctx context.Context, hash string) (*domain.Session, error) {
	session, err := s.MemoryStore.FindSessionByTokenHash(ctx, hash)
	if err == nil {
		// The read observes a valid session just before its revocation commits.
		s.retire(hash)
	}
	return session, err
}

func TestWebSocketRevokedDuringSessionLookup(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("revoked handshake reached the backend")
	}))
	defer backend.Close()
	store := &revokeOnLookupStore{MemoryStore: testStore(backend.URL + "/emby")}
	store.Sessions[HashToken("gateway-token")] = testSession()
	server := NewServer(Config{}, store)
	defer server.Close()
	store.retire = server.EndSession
	request := httptest.NewRequest(http.MethodGet, "/emby/embywebsocket?api_key=gateway-token", nil)
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "websocket")
	defer func() {
		if got := recover(); got != http.ErrAbortHandler {
			t.Fatalf("revoked handshake recovered %v, want http.ErrAbortHandler", got)
		}
	}()
	server.ServeHTTP(httptest.NewRecorder(), request)
}
