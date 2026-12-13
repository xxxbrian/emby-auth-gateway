package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// WebSocket opcodes: text, continuation, ping, pong.
const wsText, wsContinuation, wsPing, wsPong byte = 0x1, 0x0, 0x9, 0xa

func writeWSFrame(t *testing.T, conn net.Conn, fin bool, opcode byte, payload []byte, masked bool) {
	t.Helper()
	head := []byte{opcode}
	if fin {
		head[0] |= 0x80
	}
	n, mask := len(payload), byte(0)
	if n > 0xffff {
		t.Fatalf("test frame too large: %d bytes", n)
	}
	if masked {
		mask = 0x80
	}
	if n < 126 {
		head = append(head, byte(n)|mask)
	} else {
		head = append(head, 126|mask, byte(n>>8), byte(n))
	}
	body := payload
	if masked {
		key := []byte{0x11, 0x22, 0x33, 0x44}
		head = append(head, key...)
		body = make([]byte, n)
		for i, c := range payload {
			body[i] = c ^ key[i%4]
		}
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write(append(head, body...)); err != nil {
		t.Fatalf("write frame opcode %#x: %v", opcode, err)
	}
}

func readWSFrame(t *testing.T, conn io.Reader) (payload []byte, opcode byte, fin bool) {
	t.Helper()
	if socket, ok := conn.(net.Conn); ok {
		_ = socket.SetReadDeadline(time.Now().Add(5 * time.Second))
	}
	var head [2]byte
	if _, err := io.ReadFull(conn, head[:]); err != nil {
		t.Fatalf("read frame header: %v", err)
	}
	n, masked := int(head[1]&0x7f), head[1]&0x80 != 0
	if head[0]&0x70 != 0 || n == 127 {
		t.Fatal("unexpected WebSocket extension or large frame in small-message fixture")
	}
	if n == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(conn, ext[:]); err != nil {
			t.Fatalf("read frame length: %v", err)
		}
		n = int(ext[0])<<8 | int(ext[1])
	}
	var key [4]byte
	if masked {
		if _, err := io.ReadFull(conn, key[:]); err != nil {
			t.Fatalf("read frame mask: %v", err)
		}
	}
	payload = make([]byte, n)
	if _, err := io.ReadFull(conn, payload); err != nil {
		t.Fatalf("read frame payload: %v", err)
	}
	for i := 0; masked && i < n; i++ {
		payload[i] ^= key[i%4]
	}
	return payload, head[0] & 0x0f, head[0]&0x80 != 0
}

// suppressedEvent carries the shared backend identity: never deliver it.
func suppressedEvent(messageType string) []byte {
	return []byte(`{"Data":{"UserId":"backend-user","SessionId":"backend-session","ItemId":"backend-item"},"MessageType":"` + messageType + `"}`)
}

// routedEventJSON is an ordinary event that must be projected onto the gateway.
func routedEventJSON(messageType, messageID string) []byte {
	return []byte(`{"Data":{"Command":"Pause","ControllingUserId":"backend-user","UserId":"backend-user","ServerId":"backend-server","PlaybackPositionTicks":9007199254740993,"AccessToken":"backend-token","Detail":"api_key=backend-token"},"MessageId":"` + messageID + `","MessageType":"` + messageType + `"}`)
}

type routedDownlink struct {
	MessageType string
	MessageID   string
	Data        struct {
		ServerID              string
		UserID                string
		ControllingUserID     string
		PlaybackPositionTicks json.Number
		Command               string
	}
}

func (h *upgradeLifecycleHarness) requireRoutedEvent(t *testing.T, tunnel upgradeTunnel, wantType, wantID string) {
	t.Helper()
	payload, opcode, fin := readWSFrame(t, tunnel.client)
	if opcode != wsText || !fin {
		t.Fatalf("expected routed %s, got opcode %#x fin=%v payload %q", wantType, opcode, fin, payload)
	}
	var event routedDownlink
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&event); err != nil {
		t.Fatalf("decode routed %s: %v (%s)", wantType, err, payload)
	}
	if event.MessageType != wantType || event.MessageID != wantID {
		t.Fatalf("routed type/id = %q/%q, want %q/%q: %s", event.MessageType, event.MessageID, wantType, wantID, payload)
	}
	if strings.Contains(string(payload), "backend-token") || strings.Contains(string(payload), "backend-user") || strings.Contains(string(payload), "backend-server") {
		t.Fatalf("routed %s leaks backend identity or credentials: %s", wantType, payload)
	}
	// "gateway-user" is the synthetic user of testSession/testStore.
	data := event.Data
	if data.Command != "Pause" || data.PlaybackPositionTicks.String() != "9007199254740993" || data.ServerID != h.server.cfg.GatewayServerID || data.UserID != "gateway-user" || data.ControllingUserID != "gateway-user" {
		t.Fatalf("routed %s data = %+v", wantType, data)
	}
}

func TestWebSocketDownlinkEventIsolation(t *testing.T) {
	h := newUpgradeLifecycleHarness(t, time.Hour)
	tunnel := h.open(t, "gateway-token")
	suppressed := strings.Fields("Sessions sessionevents ActivityLogEntry userdatachanged UserUpdated userpolicyupdated USERCONFIGURATIONUPDATED PlaybackStart playbackstopped PlaybackProgress")
	general := strings.Fields("LibraryChanged Play Playstate GeneralCommand ServerRestarting")
	// Ordered tunnel: every ordinary event must be the very next frame.
	for i, messageType := range suppressed {
		writeWSFrame(t, tunnel.backend, true, wsText, suppressedEvent(messageType), false)
		wantType, wantID := general[i%len(general)], "event-"+messageType
		writeWSFrame(t, tunnel.backend, true, wsText, routedEventJSON(wantType, wantID), false)
		h.requireRoutedEvent(t, tunnel, wantType, wantID)
	}

	// Reassemble fragments before classifying, and keep interleaved control frames.
	fragmented := suppressedEvent("PlaybackProgress")
	cut := bytes.Index(fragmented, []byte(`"MessageType"`))
	if cut <= 0 {
		t.Fatalf("fragmented event has no trailing MessageType: %s", fragmented)
	}
	writeWSFrame(t, tunnel.backend, false, wsText, fragmented[:cut], false)
	writeWSFrame(t, tunnel.backend, true, wsPing, []byte("probe"), false)
	writeWSFrame(t, tunnel.backend, true, wsContinuation, fragmented[cut:], false)
	if payload, opcode, _ := readWSFrame(t, tunnel.client); opcode != wsPing || string(payload) != "probe" {
		t.Fatalf("interleaved ping = opcode %#x payload %q", opcode, payload)
	}
	writeWSFrame(t, tunnel.client, true, wsPong, []byte("probe"), true)
	if payload, opcode, _ := readWSFrame(t, tunnel.backend); opcode != wsPong || string(payload) != "probe" {
		t.Fatalf("client pong reached upstream as opcode %#x payload %q", opcode, payload)
	}
	writeWSFrame(t, tunnel.backend, true, wsText, routedEventJSON("ServerRestarting", "after-fragments"), false)
	h.requireRoutedEvent(t, tunnel, "ServerRestarting", "after-fragments")
}

func TestWebSocketUplinkAndControlFramesPassThrough(t *testing.T) {
	h := newUpgradeLifecycleHarness(t, time.Hour)
	tunnel := h.open(t, "gateway-token")
	subscription := []byte(`{"MessageType":"SessionsStart","Data":"0,1500"}`)
	writeWSFrame(t, tunnel.client, true, wsText, subscription, true)
	if payload, opcode, fin := readWSFrame(t, tunnel.backend); opcode != wsText || !fin || !bytes.Equal(payload, subscription) {
		t.Fatalf("subscription reached upstream as opcode %#x fin=%v payload %q", opcode, fin, payload)
	}
	writeWSFrame(t, tunnel.client, true, wsPing, []byte("client-ping"), true)
	if payload, opcode, _ := readWSFrame(t, tunnel.backend); opcode != wsPing || string(payload) != "client-ping" {
		t.Fatalf("client ping reached upstream as opcode %#x payload %q", opcode, payload)
	}
	writeWSFrame(t, tunnel.backend, true, wsPong, []byte("client-ping"), false)
	if payload, opcode, _ := readWSFrame(t, tunnel.client); opcode != wsPong || string(payload) != "client-ping" {
		t.Fatalf("upstream pong reached client as opcode %#x payload %q", opcode, payload)
	}
}
