package gateway

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	upgradeTestOldToken = "old-backend-token"
	upgradeTestNewToken = "new-backend-token"
)

func newUpgradeTestGateway(t *testing.T, backend http.HandlerFunc) string {
	t.Helper()
	be := httptest.NewServer(backend)
	t.Cleanup(be.Close)
	store := testStore(be.URL + "/emby")
	source := store.UpstreamSources["source"]
	source.BackendToken = upgradeTestOldToken
	store.UpstreamSources["source"] = source
	store.Sessions[HashToken("gateway-token")] = testSession()
	server := NewServer(Config{GatewayBasePath: "/emby"}, store)
	gw := httptest.NewServer(server)
	t.Cleanup(gw.Close)
	t.Cleanup(func() { _ = server.Close() })
	return gw.Listener.Addr().String()
}

// upgradeHandshake sends one raw HTTP/1.1 websocket handshake and returns its
// status line. Deadlines keep a stalled gateway from hanging the suite; the
// connection is closed on return so the proxy tears the upstream socket down.
func upgradeHandshake(t *testing.T, host string) string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", host, 5*time.Second)
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	request := "GET /emby/embywebsocket?api_key=gateway-token&deviceId=device HTTP/1.1\r\n" +
		"Host: " + host + "\r\n" +
		"Connection: Upgrade\r\nUpgrade: websocket\r\n" +
		"Sec-WebSocket-Key: key\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	status, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("read handshake status: %v", err)
	}
	return strings.TrimSpace(status)
}

func requireSwitchingProtocols(t *testing.T, status string) {
	t.Helper()
	if !strings.HasPrefix(status, "HTTP/1.1 101") {
		t.Fatalf("handshake status = %q, want 101 Switching Protocols", status)
	}
}

func switchWebSocket(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		t.Errorf("backend response writer does not support hijacking")
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		t.Errorf("hijack backend connection: %v", err)
		http.Error(w, "hijack failed", http.StatusInternalServerError)
		return
	}
	defer conn.Close()
	if _, err := rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"); err == nil {
		_ = rw.Flush()
	}
}

func TestWebSocketPreflightCachesOnlySuccessfulProbes(t *testing.T) {
	for _, firstStatus := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(firstStatus), func(t *testing.T) {
			checkPreflightReconnect(t, firstStatus)
		})
	}
}

func checkPreflightReconnect(t *testing.T, firstStatus int) {
	var probes, handshakes atomic.Int32
	host := newUpgradeTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/System/Info":
			if got := r.Header.Get("X-Emby-Token"); got != upgradeTestOldToken {
				t.Errorf("preflight probe token = %q, want %q", got, upgradeTestOldToken)
			}
			if probes.Add(1) == 1 {
				w.WriteHeader(firstStatus)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/emby/embywebsocket":
			handshakes.Add(1)
			if got := r.Header.Get("X-Emby-Token"); got != upgradeTestOldToken {
				t.Errorf("handshake token = %q, want %q", got, upgradeTestOldToken)
			}
			switchWebSocket(t, w)
		default:
			t.Errorf("unexpected backend request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	for i := 0; i < 2; i++ {
		requireSwitchingProtocols(t, upgradeHandshake(t, host))
	}
	wantProbes := int32(1)
	if firstStatus != http.StatusOK {
		wantProbes = 2
	}
	if got := probes.Load(); got != wantProbes {
		t.Fatalf("probes for two successful handshakes = %d, want %d", got, wantProbes)
	}
	if got := handshakes.Load(); got != 2 {
		t.Fatalf("handshakes = %d, want 2", got)
	}
}

func TestWebSocketPreflightHandshakeUnauthorizedBypassesProbeCache(t *testing.T) {
	var probes, logins, handshakes atomic.Int32
	var handshakeRejected atomic.Bool
	host := newUpgradeTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/System/Info":
			if got := r.Header.Get("X-Emby-Token"); got != upgradeTestOldToken {
				t.Errorf("probe token = %q, want %q", got, upgradeTestOldToken)
			}
			probes.Add(1)
			// The default endpoint looks healthy until a handshake proves the
			// shared token expired; only then is its 401 authoritative.
			if handshakeRejected.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/emby/Users/AuthenticateByName":
			logins.Add(1)
			writeTestJSON(w, map[string]any{"AccessToken": upgradeTestNewToken, "ServerId": "backend-server", "User": map[string]any{"Id": "backend-user", "Name": "shared"}})
		case "/emby/Sessions/Logout":
			w.WriteHeader(http.StatusOK)
		case "/emby/embywebsocket":
			switch attempt := handshakes.Add(1); {
			case attempt <= 2:
				if got := r.Header.Get("X-Emby-Token"); got != upgradeTestOldToken {
					t.Errorf("handshake %d token = %q, want %q", attempt, got, upgradeTestOldToken)
				}
				if attempt == 1 {
					switchWebSocket(t, w)
					return
				}
				handshakeRejected.Store(true)
				w.WriteHeader(http.StatusUnauthorized) // genuine handshake rejection
			default:
				if got := r.Header.Get("X-Emby-Token"); got != upgradeTestNewToken {
					t.Errorf("retry handshake token = %q, want %q", got, upgradeTestNewToken)
				}
				if got := r.URL.Query().Get("api_key"); got != upgradeTestNewToken {
					t.Errorf("retry handshake api_key = %q, want %q", got, upgradeTestNewToken)
				}
				switchWebSocket(t, w)
			}
		default:
			t.Errorf("unexpected backend request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	requireSwitchingProtocols(t, upgradeHandshake(t, host))
	// Second connection: cached preflight passes, the handshake itself 401s, so
	// the refresh path must re-probe instead of trusting the cached success.
	requireSwitchingProtocols(t, upgradeHandshake(t, host))
	if got := probes.Load(); got != 2 {
		t.Fatalf("/System/Info probes = %d, want 2 (cached preflight + 401 bypass)", got)
	}
	if got := logins.Load(); got != 1 {
		t.Fatalf("backend logins = %d, want 1", got)
	}
	if got := handshakes.Load(); got != 3 {
		t.Fatalf("handshakes = %d, want 3 (success, 401, successful retry)", got)
	}
}
