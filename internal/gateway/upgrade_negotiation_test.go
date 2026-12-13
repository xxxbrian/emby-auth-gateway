package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	// Clients must not be able to negotiate frame compression: the proxy has
	// to inspect (and rewrite) relayed JSON payloads.
	upgradeTestExtension = "permessage-deflate"
	// Default Config.GatewayServerID, which the downlink must present.
	upgradeTestGatewayServerID = "emby-auth-gateway"
)

type recordedUpgrade struct {
	token         string
	extensions    string
	authorization string
}

// dialWebSocketUpgrade sends one raw HTTP/1.1 websocket handshake. The
// returned reader keeps ownership of whatever the backend already sent after
// the response head, so tests can decode frames that were coalesced with it.
func dialWebSocketUpgrade(t *testing.T, host, extensions string) (*http.Response, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", host, 5*time.Second)
	if err != nil {
		t.Fatalf("dial gateway: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	req, err := http.NewRequest(http.MethodGet, "http://"+host+"/emby/embywebsocket?api_key=gateway-token&deviceId=device", nil)
	if err != nil {
		t.Fatalf("new handshake request: %v", err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	req.Header.Set("Sec-WebSocket-Version", "13")
	if extensions != "" {
		req.Header.Set("Sec-WebSocket-Extensions", extensions)
	}
	if err := req.Write(conn); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		t.Fatalf("read handshake response: %v", err)
	}
	return resp, br
}

func libraryChangedEvent(t *testing.T) []byte {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"MessageType": "LibraryChanged",
		"MessageId":   "library-event-1",
		"Data": map[string]any{
			// Exercise both credentials outside dedicated token fields.
			"Token":        upgradeTestNewToken,
			"UserId":       "backend-user",
			"ServerId":     "backend-server",
			"Detail":       "api_key=" + upgradeTestNewToken,
			"LegacyDetail": "api_key=" + upgradeTestOldToken,
			"ItemsAdded":   []string{"item-1"},
		},
	})
	if err != nil {
		t.Fatalf("marshal LibraryChanged event: %v", err)
	}
	return payload
}

// The handshake, the one-time 401 retry and the relayed event must all ignore
// client frame-extension offers, and the downlink must use the refreshed
// snapshot's rewrite rules without exposing either backend credential.
func TestWebSocketUpgradeStripsClientExtensionsAcrossRefresh(t *testing.T) {
	event := libraryChangedEvent(t)
	releaseUpstream := make(chan struct{})
	t.Cleanup(func() { close(releaseUpstream) })

	var mu sync.Mutex
	var probes int
	var handshakes []recordedUpgrade
	host := newUpgradeTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/System/Info":
			mu.Lock()
			probes++
			probe := probes
			mu.Unlock()
			// The upgrade preflight trusts the original token, then the
			// rejected handshake makes the confirming probe authoritative.
			if probe == 1 {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		case "/emby/Users/AuthenticateByName":
			writeTestJSON(w, map[string]any{"AccessToken": upgradeTestNewToken, "ServerId": "backend-server", "User": map[string]any{"Id": "backend-user", "Name": "shared"}})
		case "/emby/Sessions/Logout":
			w.WriteHeader(http.StatusOK)
		case "/emby/embywebsocket":
			mu.Lock()
			attempt := len(handshakes) + 1
			handshakes = append(handshakes, recordedUpgrade{
				token:         r.Header.Get("X-Emby-Token"),
				extensions:    r.Header.Get("Sec-WebSocket-Extensions"),
				authorization: r.Header.Get("X-Emby-Authorization"),
			})
			mu.Unlock()
			if attempt == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			conn, rw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Errorf("hijack backend connection: %v", err)
				return
			}
			defer conn.Close()
			if _, err := rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"); err != nil {
				t.Errorf("write 101 response: %v", err)
				return
			}
			if err := rw.Flush(); err != nil {
				t.Errorf("flush 101 response: %v", err)
				return
			}
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := conn.Write(upgradeTextFrame(event)); err != nil {
				t.Errorf("write LibraryChanged frame: %v", err)
				return
			}
			<-releaseUpstream
		default:
			t.Errorf("unexpected backend request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})

	resp, br := dialWebSocketUpgrade(t, host, upgradeTestExtension)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake status = %d, want 101 after the refresh retry", resp.StatusCode)
	}

	payload, opcode, final := readWSFrame(t, br)
	if opcode != wsText || !final {
		t.Fatal("expected the library notification in a complete text frame")
	}
	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("relayed event is not JSON: %v (%q)", err, payload)
	}
	if got := decoded["MessageType"]; got != "LibraryChanged" {
		t.Fatalf("relayed MessageType = %#v, want LibraryChanged (%q)", got, payload)
	}
	data, ok := decoded["Data"].(map[string]any)
	if !ok {
		t.Fatalf("relayed LibraryChanged event has no Data object: %q", payload)
	}
	// Downlink identity is the gateway's public snapshot, not the backend's.
	for field, want := range map[string]string{
		"UserId":   "gateway-user",
		"ServerId": upgradeTestGatewayServerID,
	} {
		if got := data[field]; got != want {
			t.Errorf("LibraryChanged Data.%s = %#v, want %q", field, got, want)
		}
	}
	for _, token := range []string{upgradeTestOldToken, upgradeTestNewToken, "gateway-token"} {
		if bytes.Contains(payload, []byte(token)) {
			t.Error("LibraryChanged event leaked a handshake credential")
		}
	}

	mu.Lock()
	recordedProbes, recorded := probes, append([]recordedUpgrade(nil), handshakes...)
	mu.Unlock()
	if len(recorded) != 2 {
		t.Fatalf("handshakes = %d, want 2 (401 then refreshed retry)", len(recorded))
	}
	for i, handshake := range recorded {
		if handshake.extensions != "" {
			t.Errorf("handshake %d forwarded client Sec-WebSocket-Extensions %q upstream", i+1, handshake.extensions)
		}
	}
	if recordedProbes != 2 {
		t.Errorf("preflight probes = %d, want 2", recordedProbes)
	}
	if recorded[0].token != upgradeTestOldToken || recorded[1].token != upgradeTestNewToken {
		t.Error("expected the retry to switch from the old credential to the refreshed one")
	}
	// The retry must present the refreshed snapshot, not just its token.
	if retry := recorded[1].authorization; !strings.Contains(retry, `UserId="backend-user"`) || !strings.Contains(retry, upgradeTestNewToken) {
		t.Error("retry authorization did not use the refreshed snapshot")
	}
}

// An upstream may not select an extension the gateway never offered. Its 101
// has to be turned into a generic 502 before the client sees the status line or
// any backend response header.
func TestWebSocketUpgradeRejectsUnnegotiatedExtensions(t *testing.T) {
	for _, offer := range []string{"", upgradeTestExtension} {
		name := "no client offer"
		if offer != "" {
			name = "client offer stripped"
		}
		t.Run(name, func(t *testing.T) {
			host := newUpgradeTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/emby/System/Info":
					w.WriteHeader(http.StatusOK)
				case "/emby/embywebsocket":
					conn, rw, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Errorf("hijack backend connection: %v", err)
						return
					}
					defer conn.Close()
					if _, err := rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Extensions: permessage-deflate\r\nX-Backend-Negotiation: negotiation-leak\r\n\r\n"); err != nil {
						t.Errorf("write 101 response: %v", err)
						return
					}
					_ = rw.Flush()
					// Stay upgrade-shaped until the gateway tears the tunnel down.
					_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
					_, _ = conn.Read(make([]byte, 1))
				default:
					t.Errorf("unexpected backend request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			})

			resp, _ := dialWebSocketUpgrade(t, host, offer)
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("handshake status = %d, want generic 502 before any 101 reaches the client", resp.StatusCode)
			}
			if got := resp.Header.Get("Sec-WebSocket-Extensions"); got != "" {
				t.Errorf("response leaked unnegotiated Sec-WebSocket-Extensions = %q", got)
			}
			if got := resp.Header.Get("X-Backend-Negotiation"); got != "" {
				t.Errorf("response leaked backend header X-Backend-Negotiation = %q", got)
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
			if err != nil {
				t.Fatalf("read 502 body: %v", err)
			}
			for _, marker := range []string{"permessage-deflate", "negotiation-leak"} {
				if strings.Contains(string(body), marker) {
					t.Errorf("502 body leaked %q: %q", marker, body)
				}
			}
		})
	}
}
