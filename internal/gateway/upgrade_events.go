package gateway

import (
	"encoding/binary"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
)

const (
	maxUpgradeMessage = 1 << 20
	maxUpgradeDrain   = 16 << 20
)

var errInvalidUpgradeFrame = errors.New("invalid backend websocket frame")

func (ex *proxyExchange) prepareUpgradeResponse(resp *http.Response, credentials map[string]struct{}) error {
	if resp.StatusCode != http.StatusSwitchingProtocols ||
		!strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") ||
		!headerHasToken(resp.Header, "Connection", "upgrade") {
		return errors.New("backend did not switch protocols")
	}
	conn, ok := resp.Body.(io.ReadWriteCloser)
	if !ok || len(resp.Header.Values("Sec-WebSocket-Extensions")) != 0 {
		return errors.New("unsupported backend websocket response")
	}
	// ReverseProxy copies 101 headers verbatim. Forward only the handshake,
	// using the identity that succeeded after any authentication retry.
	events := &upgradeEvents{ReadWriteCloser: conn, rw: ex.responseRewriter(), credentials: credentials}
	events.rw.clientToken = ""
	headers := make(http.Header)
	headers.Set("Connection", "Upgrade")
	headers.Set("Upgrade", "websocket")
	for _, key := range []string{"Sec-WebSocket-Accept", "Sec-WebSocket-Protocol"} {
		if value := resp.Header.Get(key); value != "" {
			if events.containsCredential(value) {
				return errors.New("unsafe backend websocket header")
			}
			headers.Set(key, value)
		}
	}
	resp.Status = http.StatusText(resp.StatusCode)
	resp.Header = headers
	resp.Body = events
	return nil
}

// ReverseProxy still owns both connections and copies client writes unchanged.
// Only the backend-to-client copy reads the message and output buffers.
type upgradeEvents struct {
	io.ReadWriteCloser
	rw          proxyRewriter
	credentials map[string]struct{}
	message     []byte
	messageSize int
	output      []byte
	fragmented  bool
	closed      bool
}

func (c *upgradeEvents) CloseWrite() error {
	if half, ok := c.ReadWriteCloser.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return http.ErrNotSupported
}

func (c *upgradeEvents) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(c.output) == 0 {
		if c.closed {
			return 0, io.EOF
		}
		if err := c.readFrame(); err != nil {
			return 0, err
		}
	}
	n := copy(p, c.output)
	c.output = c.output[n:]
	if len(c.output) == 0 {
		c.output = nil
	}
	return n, nil
}

func (c *upgradeEvents) readFrame() error {
	var header [2]byte
	if _, err := io.ReadFull(c.ReadWriteCloser, header[:]); err != nil {
		if err == io.EOF && c.fragmented {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	// Server frames are unmasked and no extensions were negotiated.
	if header[0]&0x70 != 0 || header[1]&0x80 != 0 {
		return errInvalidUpgradeFrame
	}
	final := header[0]&0x80 != 0
	opcode := header[0] & 0xf
	switch opcode {
	case 8, 9, 10:
		if !final || header[1] > 125 {
			return errInvalidUpgradeFrame
		}
		return c.readControl(header)
	case 0, 1:
		if (opcode == 0) != c.fragmented {
			return errInvalidUpgradeFrame
		}
	default:
		// Emby events are text. Binary and reserved opcodes cannot carry them.
		return errInvalidUpgradeFrame
	}
	size, err := upgradePayloadSize(c.ReadWriteCloser, header[1])
	if err != nil {
		return err
	}
	if size > maxUpgradeDrain-c.messageSize {
		return errInvalidUpgradeFrame
	}
	c.fragmented = !final
	c.messageSize += size
	if c.messageSize > maxUpgradeMessage {
		// A large library scan can exceed the JSON budget. Drain through
		// FIN without buffering the rest or losing the next notification.
		c.message = nil
		if final {
			c.messageSize = 0
		}
		_, err := io.CopyN(io.Discard, c.ReadWriteCloser, int64(size))
		if err == io.EOF {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	start := len(c.message)
	c.message = slices.Grow(c.message, size)[:c.messageSize]
	if _, err := io.ReadFull(c.ReadWriteCloser, c.message[start:]); err != nil {
		return err
	}
	if final {
		c.output = c.upgradeEvent(c.message)
		c.message = nil
		c.messageSize = 0
	}
	return nil
}

func upgradePayloadSize(r io.Reader, size byte) (int, error) {
	var extended [8]byte
	switch size {
	case 126:
		if _, err := io.ReadFull(r, extended[:2]); err != nil {
			return 0, err
		}
		n := binary.BigEndian.Uint16(extended[:2])
		if n < 126 {
			return 0, errInvalidUpgradeFrame
		}
		return int(n), nil
	case 127:
		if _, err := io.ReadFull(r, extended[:]); err != nil {
			return 0, err
		}
		n := binary.BigEndian.Uint64(extended[:])
		if n <= 65535 || n > maxUpgradeDrain {
			return 0, errInvalidUpgradeFrame
		}
		return int(n), nil
	default:
		return int(size), nil
	}
}

// Control frames can arrive between fragments. Forward ping/pong immediately
// and keep only the status code from a close, since its reason is free text.
func (c *upgradeEvents) readControl(header [2]byte) error {
	frame := make([]byte, 2+int(header[1]))
	copy(frame, header[:])
	if _, err := io.ReadFull(c.ReadWriteCloser, frame[2:]); err != nil {
		return err
	}
	if header[0] == 0x88 {
		if len(frame) == 3 {
			return errInvalidUpgradeFrame
		}
		if len(frame) > 4 {
			frame = frame[:4]
			frame[1] = 2
		}
		c.closed = true
		c.message = nil
	} else if c.containsCredential(string(frame[2:])) {
		// A ping must be answered with the original bytes. Abort rather
		// than forwarding a credential or silently changing the payload.
		return errInvalidUpgradeFrame
	}
	c.output = frame
	return nil
}

func (c *upgradeEvents) upgradeEvent(message []byte) []byte {
	// Reject duplicate keys before decoding into a map. UseNumber preserves
	// Emby tick positions that exceed the exact range of a float64.
	var event map[string]any
	if !jsontext.Value(message).IsValid() || decodeEmbyJSON(message, &event) != nil {
		return nil
	}
	var kind string
	for key, value := range event {
		if strings.EqualFold(key, "MessageType") {
			if kind != "" {
				return nil
			}
			kind, _ = value.(string)
			if kind == "" {
				return nil
			}
		}
	}
	// A shared account's user, activity and session events have no single
	// local owner. Replacing the UserId would attribute them to every viewer.
	switch strings.ToLower(kind) {
	case "librarychanged", "play", "playstate", "generalcommand",
		"keepalive", "forcekeepalive", "serverrestarting", "servershuttingdown", "restartrequired",
		"packageinstallationcompleted", "packageinstallationfailed", "packageinstallationcancelled":
	default:
		return nil
	}
	c.stripPrivateFields(event)
	payload, err := json.Marshal(c.rw.rewriteJSONValue(event))
	if err != nil || len(payload) > maxUpgradeMessage {
		return nil
	}
	return upgradeTextFrame(payload)
}

// Preflight and a handshake retry can each retire a credential. The final
// snapshot only knows the newest one, but events can echo earlier values.
func (c *upgradeEvents) containsCredential(s string) bool {
	if textContainsCredential(s, c.rw.upstream.token) {
		return true
	}
	for token := range c.credentials {
		if token != c.rw.upstream.token && textContainsCredential(s, token) {
			return true
		}
	}
	return false
}

func (c *upgradeEvents) stripPrivateFields(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for key, value := range x {
			switch strings.ToLower(key) {
			case "userdata", "userdatalist", "user", "sessions",
				"sessionid", "controllingsessionid", "playsessionid", "deviceid",
				"accesstoken", "token", "api_key", "apikey":
				delete(x, key)
				continue
			}
			if c.containsCredential(key) {
				delete(x, key)
				continue
			}
			x[key] = c.stripPrivateFields(value)
		}
	case []any:
		for i, value := range x {
			x[i] = c.stripPrivateFields(value)
		}
	case string:
		if c.containsCredential(x) {
			return redactedCredential
		}
	}
	return v
}

func upgradeTextFrame(payload []byte) []byte {
	frame := make([]byte, 1, 10+len(payload))
	frame[0] = 0x81
	switch n := len(payload); {
	case n <= 125:
		frame = append(frame, byte(n))
	case n <= 65535:
		frame = binary.BigEndian.AppendUint16(append(frame, 126), uint16(n))
	default:
		frame = binary.BigEndian.AppendUint64(append(frame, 127), uint64(n))
	}
	return append(frame, payload...)
}
