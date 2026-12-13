package gateway

import (
	"bytes"
	"encoding/binary"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

type frameSource struct {
	io.Reader
	io.Writer
}

func (frameSource) Close() error { return nil }

func frameStream(input []byte) *upgradeEvents {
	return &upgradeEvents{
		ReadWriteCloser: frameSource{bytes.NewReader(input), io.Discard},
		rw: proxyRewriter{
			session:     testSession(),
			clientToken: "gateway-token",
			upstream:    upstreamRequestSnapshot{token: "backend-token"},
		},
	}
}

func TestUpgradeFrameLengths(t *testing.T) {
	const prefix = `{"Data":"`
	const suffix = `","MessageType":"LibraryChanged"}`
	for _, n := range []int{125, 126, 65535, 65536, maxUpgradeMessage} {
		payload := prefix + strings.Repeat("a", n-len(prefix)-len(suffix)) + suffix
		header := []byte{0x81}
		switch {
		case n == 125:
			header = append(header, 125)
		case n <= 65535:
			header = binary.BigEndian.AppendUint16(append(header, 126), uint16(n))
		default:
			header = binary.BigEndian.AppendUint64(append(header, 127), uint64(n))
		}
		input := append(header, payload...)
		got, err := io.ReadAll(frameStream(input))
		if err != nil || !bytes.Equal(got, input) {
			t.Fatalf("message size %d: got %d bytes, err %v", n, len(got), err)
		}
	}
}

func TestUpgradeFrameSplitUTF8AndControl(t *testing.T) {
	input := []byte(`{"Data":"雪","MessageType":"Play"}`)
	split := bytes.Index(input, []byte("雪")) + 1
	wire := append([]byte{1, byte(split)}, input[:split]...)
	wire = append(wire, 0x89, 1, 'p', 0x80, byte(len(input)-split))
	wire = append(wire, input[split:]...)
	wire = append(wire, 0x88, 5, 3, 232, 'b', 'y', 'e', 0x89, 0)
	stream := frameStream(nil)
	stream.ReadWriteCloser = frameSource{iotest.OneByteReader(bytes.NewReader(wire)), io.Discard}
	if n, err := stream.Read(nil); n != 0 || err != nil {
		t.Fatalf("empty read returned %d, %v", n, err)
	}
	got, err := io.ReadAll(iotest.OneByteReader(stream))
	want := append([]byte{0x89, 1, 'p', 0x81, byte(len(input))}, input...)
	want = append(want, 0x88, 2, 3, 232)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("got %x, %v, want %x", got, err, want)
	}
}

func TestUpgradeSkipsLargeEventsAndResumesAtMessageBoundary(t *testing.T) {
	h := newUpgradeLifecycleHarness(t, time.Hour)
	tunnel := h.open(t, "gateway-token")
	large := strings.Repeat("x", maxUpgradeMessage)
	wire := upgradeTextFrame([]byte(`{"MessageType":"Sessions","Data":"` + large + `"}`))
	const prefix = `{"MessageType":"LibraryChanged","Data":"`
	first := upgradeTextFrame([]byte(prefix + large[:len(large)-len(prefix)]))
	first[0] = 1
	wire = append(wire, first...)
	wire = append(wire, 0, 1, 'x')
	wire = append(wire, 0x89, 0, 0x80, 2, '"', '}')
	wire = append(wire, upgradeTextFrame(routedEventJSON("Playstate", "after-large"))...)
	wire = append(wire, upgradeTextFrame(routedEventJSON("LibraryChanged", "next-update"))...)
	if _, err := tunnel.backend.Write(wire); err != nil {
		t.Fatal(err)
	}
	if payload, opcode, _ := readWSFrame(t, tunnel.client); opcode != wsPing || len(payload) != 0 {
		t.Fatal("expected ping while skipping a fragmented notification")
	}
	h.requireRoutedEvent(t, tunnel, "Playstate", "after-large")
	h.requireRoutedEvent(t, tunnel, "LibraryChanged", "next-update")
}

func TestUpgradeFrameDrainLimitSpansFragments(t *testing.T) {
	first := upgradeTextFrame(make([]byte, maxUpgradeMessage+1))
	first[0] = 1
	// The second fragment alone would fit. Reject the combined length
	// from the header, before waiting for the rest of its payload.
	remaining := binary.BigEndian.AppendUint64([]byte{0x80, 127}, maxUpgradeDrain-maxUpgradeMessage)
	out, err := io.ReadAll(frameStream(append(first, remaining...)))
	if err != errInvalidUpgradeFrame || len(out) != 0 {
		t.Fatalf("got %d bytes, err %v", len(out), err)
	}
}

func TestUpgradeFrameRejectsInvalidOrOversizedInput(t *testing.T) {
	for name, wire := range map[string][]byte{
		"reserved bit":       {0xc1, 0},
		"masked":             {0x81, 0x80},
		"binary":             {0x82, 0},
		"unknown opcode":     {0x8b, 0},
		"unexpected end":     {0x80, 0},
		"missing end":        {1, 0},
		"new message":        {1, 0, 0x81, 0},
		"split ping":         {9, 0},
		"oversized control":  {0x89, 126},
		"short close":        {0x88, 1, 0},
		"credential ping":    append([]byte{0x89, 13}, "backend-token"...),
		"overlong length":    {0x81, 126, 0, 125},
		"overlong long size": {0x81, 127, 0, 0, 0, 0, 0, 0, 255, 255},
		"huge":               {0x81, 127, 128, 0, 0, 0, 0, 0, 0, 0},
		"truncated drain":    binary.BigEndian.AppendUint64([]byte{0x81, 127}, maxUpgradeMessage+1),
		"truncated payload":  {0x81, 3, 'a'},
	} {
		t.Run(name, func(t *testing.T) {
			if out, err := io.ReadAll(frameStream(wire)); err == nil || len(out) != 0 {
				t.Fatalf("got %d bytes, err %v", len(out), err)
			}
		})
	}
}

func TestUpgradeEventsRequireUnambiguousNotification(t *testing.T) {
	var wire []byte
	for _, invalid := range []string{
		`{"MessageType":"Sessions","MessageType":"Play"}`,
		`{"MessageType":"Play","messagetype":"Sessions"}`,
		`{"Data":{"MessageType":"Play"}}`,
		`{"MessageType":"LibraryChanged"}{}`,
		`{"MessageType":"PrivatePluginEvent"}`,
		`{"MessageType":null}`,
		`{"MessageType":"Play","Data":"` + "\xff" + `"}`,
	} {
		wire = append(wire, upgradeTextFrame([]byte(invalid))...)
	}
	wire = append(wire, upgradeTextFrame([]byte(`{"MessageType":"Play","Data":{
		"UserData":{"Played":true},"Tracks":[{"Token":"backend-token","Id":"item","DeviceId":"private"}],
		"sessionId":"private","ControllingSessionId":"private","PlaySessionId":"private","backend-token":"value"
	}}`))...)
	got, err := io.ReadAll(frameStream(wire))
	want := upgradeTextFrame([]byte(`{"Data":{"Tracks":[{"Id":"item"}]},"MessageType":"Play"}`))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("unexpected event stream of length %d, err %v", len(got), err)
	}
}

func TestUpgradeEventsScrubHandshakeCredentials(t *testing.T) {
	wire := upgradeTextFrame([]byte(`{"MessageType":"GeneralCommand","Data":["%6Fld-secret","older&#45;secret","gateway-token","other"]}`))
	stream := frameStream(wire)
	stream.credentials = map[string]struct{}{"old-secret": {}, "older-secret": {}, "gateway-token": {}}
	got, err := io.ReadAll(stream)
	want := upgradeTextFrame([]byte(`{"Data":["[redacted]","[redacted]","[redacted]","other"],"MessageType":"GeneralCommand"}`))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("incorrect credential redaction, err %v", err)
	}
}

func TestUpgradeHandshakeForwardsOnlyWebSocketHeaders(t *testing.T) {
	ex := &proxyExchange{server: &Server{}, session: testSession(), upstream: upstreamRequestSnapshot{token: "backend-token"}}
	resp, err := (upgrade101RoundTripper{}).RoundTrip(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	resp.Status = "101 backend-token"
	resp.Header.Set("Set-Cookie", "private=backend-token")
	resp.Header.Set("X-Emby-Token", "backend-token")
	resp.Header.Set("Sec-WebSocket-Accept", "accepted")
	resp.Header.Set("Sec-WebSocket-Protocol", "example")
	if err := ex.prepareUpgradeResponse(resp, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(resp.Status, "backend-token") || len(resp.Header) != 4 ||
		resp.Header.Get("Sec-WebSocket-Accept") != "accepted" || resp.Header.Get("Sec-WebSocket-Protocol") != "example" {
		t.Fatal("unexpected handshake headers")
	}
	if err := resp.Body.(*upgradeEvents).CloseWrite(); err != http.ErrNotSupported {
		t.Fatalf("unexpected half close result: %v", err)
	}
}
