package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gateUpstream is a fake Emby that issues a new token per login and records
// the order of logins, logouts and gate events.
type gateUpstream struct {
	*httptest.Server
	mu        sync.Mutex
	logins    int
	events    []string
	loggedOut []string
}

func (u *gateUpstream) record(event string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.events = append(u.events, event)
}

func (u *gateUpstream) snapshot() ([]string, []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.events...), append([]string(nil), u.loggedOut...)
}

func newGateUpstream(t *testing.T) *gateUpstream {
	t.Helper()
	u := &gateUpstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/System/Info/Public":
			_, _ = w.Write([]byte(`{"Id":"server","ServerName":"Test Emby","Version":"4.8.0"}`))
		case "/Users/AuthenticateByName":
			body, _ := io.ReadAll(r.Body)
			var payload map[string]string
			_ = json.Unmarshal(body, &payload)
			if payload["Pw"] != "secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			u.mu.Lock()
			u.logins++
			token := fmt.Sprintf("token-%d", u.logins)
			u.events = append(u.events, "login")
			u.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"AccessToken":%q,"ServerId":"server","User":{"Id":"backend-user"}}`, token)
		case "/Sessions/Logout":
			u.mu.Lock()
			u.loggedOut = append(u.loggedOut, r.Header.Get("X-Emby-Authorization"))
			u.events = append(u.events, "logout")
			u.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(u.Close)
	return u
}

func TestReconfigureGateRunsAfterProbeAndOnlyAroundSwap(t *testing.T) {
	app := newTestApp(t)
	upstream := newGateUpstream(t)
	seedUpstream(t, app, upstream.URL, "backend", "secret")

	var gateCtx context.Context
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := ReconfigureUpstream(parent, app, UpstreamReconfigureInput{
		EmbyBaseURL:     upstream.URL,
		BackendUsername: "backend2",
		BackendPassword: "secret",
		Gate: func(ctx context.Context) (func(bool), error) {
			gateCtx = ctx
			upstream.record("gate")
			return func(swapped bool) { upstream.record(fmt.Sprintf("release swapped=%t", swapped)) }, nil
		},
	})
	if err != nil {
		t.Fatalf("reconfigure: %v", err)
	}
	if gateCtx != parent {
		t.Fatal("gate must receive the caller's context, not the probe timeout")
	}
	events, _ := upstream.snapshot()
	// seed login, probe login, gate, release (swap commits), then the old token logout.
	want := []string{"login", "login", "gate", "release swapped=true", "logout"}
	if fmt.Sprint(events) != fmt.Sprint(want) {
		t.Fatalf("events=%v want %v", events, want)
	}
	source, err := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	if err != nil {
		t.Fatal(err)
	}
	if source.GetString("backend_token") != "token-2" || source.GetString("backend_username") != "backend2" {
		t.Fatalf("stored token=%q username=%q", source.GetString("backend_token"), source.GetString("backend_username"))
	}
}

func TestReconfigureGateRefusalLeavesConfigAndLogsOutProbeToken(t *testing.T) {
	app := newTestApp(t)
	upstream := newGateUpstream(t)
	seedUpstream(t, app, upstream.URL, "backend", "secret")

	refused := errors.New("busy")
	_, err := ReconfigureUpstream(context.Background(), app, UpstreamReconfigureInput{
		EmbyBaseURL:     upstream.URL,
		BackendUsername: "backend2",
		BackendPassword: "secret",
		Gate: func(context.Context) (func(bool), error) {
			upstream.record("gate")
			return nil, refused
		},
	})
	if !errors.Is(err, refused) {
		t.Fatalf("err=%v want gate error", err)
	}
	events, loggedOut := upstream.snapshot()
	if fmt.Sprint(events) != fmt.Sprint([]string{"login", "login", "gate", "logout"}) {
		t.Fatalf("events=%v", events)
	}
	if len(loggedOut) != 1 || !strings.Contains(loggedOut[0], `Token="token-2"`) {
		t.Fatalf("logged out %v, want the probe token", loggedOut)
	}
	source, err := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	if err != nil {
		t.Fatal(err)
	}
	if source.GetString("backend_token") != "token-1" || source.GetString("backend_username") != "backend" {
		t.Fatalf("config changed: token=%q username=%q", source.GetString("backend_token"), source.GetString("backend_username"))
	}
}

func TestReconfigureCanceledGateBoundsProbeLogout(t *testing.T) {
	t.Parallel()
	unblock := make(chan struct{})
	var logouts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/System/Info/Public":
			_, _ = w.Write([]byte(`{"Id":"server"}`))
		case "/Users/AuthenticateByName":
			_, _ = w.Write([]byte(`{"AccessToken":"candidate","ServerId":"server","User":{"Id":"user"}}`))
		case "/Sessions/Logout":
			logouts.Add(1)
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		}
	}))
	defer upstream.Close()
	app := newTestApp(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan struct{})
	defer func() {
		cancel()
		close(unblock)
		<-finished
	}()
	var err error
	go func() {
		defer close(finished)
		_, err = ReconfigureUpstream(ctx, app, UpstreamReconfigureInput{
			EmbyBaseURL: upstream.URL, BackendUsername: "backend", BackendPassword: "secret", AllowCreate: true,
			Gate: func(context.Context) (func(bool), error) {
				cancel()
				return nil, context.Canceled
			},
		})
	}()
	select {
	case <-finished:
		if !errors.Is(err, context.Canceled) || logouts.Load() != 1 {
			t.Fatalf("error = %v, logout attempts = %d, want cancellation and one detached attempt", err, logouts.Load())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("rollback exceeded the logout grace period")
	}
}

func TestReconfigureValidationFailsBeforeGate(t *testing.T) {
	app := newTestApp(t)
	upstream := newGateUpstream(t)
	seedUpstream(t, app, upstream.URL, "backend", "secret")

	for name, input := range map[string]UpstreamReconfigureInput{
		"bad url":      {EmbyBaseURL: "not a url", BackendUsername: "backend", BackendPassword: "secret"},
		"bad password": {EmbyBaseURL: upstream.URL, BackendUsername: "backend", BackendPassword: "wrong"},
	} {
		input.Gate = func(context.Context) (func(bool), error) {
			t.Fatalf("%s: gate taken before validation/probe failed", name)
			return nil, nil
		}
		if _, err := ReconfigureUpstream(context.Background(), app, input); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}
}
