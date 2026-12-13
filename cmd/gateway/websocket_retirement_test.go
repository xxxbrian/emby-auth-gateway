package main

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/controlplane"
	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
)

func TestSessionRetirementClosesSessionWebSockets(t *testing.T) {
	t.Setenv("GATEWAY_AUDIO_TRANSCODING_ENABLED", "false")
	t.Setenv("GATEWAY_WEB_SUBTITLES_ENABLED", "false")
	t.Setenv("GATEWAY_WEB_ASSETS_DIR", "")
	app, _ := newTestAppWithUpstream(t, http.HandlerFunc(servePingUpgrade))
	controlplane.BindGatewayUserSessionRevocation(app)
	runtime := bindGatewayRuntime(app)
	t.Cleanup(func() {
		if err := runtime.close(); err != nil {
			t.Error(err)
		}
	})
	router, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := httptest.NewUnstartedServer(nil)
	event := &core.ServeEvent{App: app, Router: router, Server: endpoint.Config}
	if err := app.OnServe().Trigger(event, func(e *core.ServeEvent) error {
		handler, err := e.Router.BuildMux()
		e.Server.Handler = handler
		return err
	}); err != nil {
		t.Fatal(err)
	}
	endpoint.Start()
	t.Cleanup(endpoint.Close)
	viewerID := createTestUser(t, app)
	peerID := createTestUserWithName(t, app, "bob", "peer-user")
	expires := time.Now().UTC().Add(time.Hour)
	revokedID := createGatewaySession(t, app, viewerID, gateway.HashToken("viewer-revoked"), expires, nil)
	createGatewaySession(t, app, viewerID, gateway.HashToken("viewer-deleted"), expires, nil)
	createGatewaySession(t, app, viewerID, gateway.HashToken("viewer-disabled"), expires, nil)
	createGatewaySession(t, app, peerID, gateway.HashToken("peer-session"), expires, nil)

	conns := map[string]net.Conn{}
	for _, token := range []string{"viewer-revoked", "viewer-deleted", "viewer-disabled", "peer-session"} {
		conns[token] = dialUpgrade(t, endpoint.Listener.Addr().String(), token)
	}

	// A rolled-back revocation must leave every socket connected.
	rolledBack := errors.New("roll back revocation")
	err = app.RunInTransaction(func(txApp core.App) error {
		if err := controlplane.RevokeSessionByID(t.Context(), txApp, revokedID); err != nil {
			return err
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("rollback transaction error = %v, want %v", err, rolledBack)
	}
	for token, conn := range conns {
		assertSocketOpen(t, token, conn)
	}

	// Revoking one session closes that session's socket and no other.
	if err := controlplane.RevokeSessionByID(t.Context(), app, revokedID); err != nil {
		t.Fatal(err)
	}
	assertSocketClosed(t, "viewer-revoked", conns["viewer-revoked"])
	assertSocketOpen(t, "viewer-deleted", conns["viewer-deleted"])
	assertSocketOpen(t, "viewer-disabled", conns["viewer-disabled"])
	assertSocketOpen(t, "peer-session", conns["peer-session"])

	// Deleting a session record closes its socket.
	deleted, err := app.FindFirstRecordByData("gateway_sessions", "gateway_token_hash", gateway.HashToken("viewer-deleted"))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Delete(deleted); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	assertSocketClosed(t, "viewer-deleted", conns["viewer-deleted"])
	assertSocketOpen(t, "viewer-disabled", conns["viewer-disabled"])
	assertSocketOpen(t, "peer-session", conns["peer-session"])

	// Disabling the user closes the remaining sessions of that user only.
	if err := controlplane.SetUserEnabled(t.Context(), app, viewerID, false); err != nil {
		t.Fatal(err)
	}
	assertSocketClosed(t, "viewer-disabled", conns["viewer-disabled"])
	assertSocketOpen(t, "peer-session", conns["peer-session"])
}

func servePingUpgrade(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/emby/embywebsocket" {
		_, _ = io.WriteString(w, `{"Id":"server-capture","ServerName":"Synthetic Emby","Version":"4.9.5.0"}`)
		return
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
	_ = rw.Flush()
	// Each client probe is an empty masked ping. Reply with an empty pong.
	var ping [6]byte
	for {
		if _, err := io.ReadFull(rw, ping[:]); err != nil {
			return
		}
		if _, err := conn.Write([]byte{0x8a, 0}); err != nil {
			return
		}
	}
}

func dialUpgrade(t *testing.T, addr, token string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial websocket for %q: %v", token, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = conn.Write([]byte("GET /emby/embywebsocket?api_key=" + token + " HTTP/1.1\r\nHost: " + addr +
		"\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"))
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("websocket handshake for %q failed: %v", token, err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("websocket handshake for %q returned %s", token, response.Status)
	}
	return conn
}

func assertSocketOpen(t *testing.T, token string, conn net.Conn) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte{0x89, 0x80, 1, 2, 3, 4}); err != nil {
		t.Fatalf("session %q ping failed: %v", token, err)
	}
	var pong [2]byte
	if _, err := io.ReadFull(conn, pong[:]); err != nil || pong != [2]byte{0x8a, 0} {
		t.Fatalf("session %q expected pong, got %x, %v", token, pong, err)
	}
}

func assertSocketClosed(t *testing.T, token string, conn net.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err := conn.Read(make([]byte, 1))
	var timeout net.Error
	switch {
	case err == nil:
		t.Errorf("session %q websocket received data on an idle connection", token)
	case errors.As(err, &timeout) && timeout.Timeout():
		t.Errorf("session %q websocket still connected, want closed", token)
	}
}
