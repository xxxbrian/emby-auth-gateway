package controlplane

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

type genConcurrentGate struct {
	arrived chan struct{}
	permit  chan struct{}
}

func genConcurrentNewGate() *genConcurrentGate {
	return &genConcurrentGate{arrived: make(chan struct{}, 2), permit: make(chan struct{}, 2)}
}

func (g *genConcurrentGate) wait(ctx context.Context) (func(bool), error) {
	g.arrived <- struct{}{}
	select {
	case <-g.permit:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func genConcurrentWait(t *testing.T, g *genConcurrentGate) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for range 2 {
		select {
		case <-g.arrived:
		case <-timeout:
			t.Fatal("both probes did not reach the gate")
		}
	}
}

func genConcurrentRelease(g *genConcurrentGate, count int) {
	for range count {
		g.permit <- struct{}{}
	}
}

type genConcurrentLogout struct{ token, deviceID string }

type genConcurrentUpstream struct {
	server    *httptest.Server
	sameToken bool
	mu        sync.Mutex
	tokens    []string
	devices   []string
	logouts   []genConcurrentLogout
}

func genConcurrentNewUpstream(t *testing.T, sameToken bool) *genConcurrentUpstream {
	t.Helper()
	u := &genConcurrentUpstream{sameToken: sameToken}
	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/System/Info/Public":
			_, _ = w.Write([]byte(`{"Id":"live-server","ServerName":"live","Version":"4.9"}`))
		case "/Users/AuthenticateByName":
			deviceID := genConcurrentDeviceID(r)
			u.mu.Lock()
			token := "collision-token"
			if !u.sameToken {
				token = fmt.Sprintf("fresh-token-%d", len(u.tokens)+1)
			}
			u.tokens = append(u.tokens, token)
			u.devices = append(u.devices, deviceID)
			u.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"AccessToken":%q,"ServerId":"live-server","User":{"Id":"live-user"}}`, token)
		case "/Sessions/Logout":
			u.mu.Lock()
			u.logouts = append(u.logouts, genConcurrentLogout{token: genConcurrentToken(r), deviceID: genConcurrentDeviceID(r)})
			u.mu.Unlock()
		}
	}))
	t.Cleanup(u.server.Close)
	return u
}

func genConcurrentDeviceID(r *http.Request) string {
	header := r.Header.Get("X-Emby-Authorization")
	const prefix = `DeviceId="`
	value := strings.SplitN(header, prefix, 2)
	if len(value) != 2 {
		return ""
	}
	return strings.SplitN(value[1], `"`, 2)[0]
}

func genConcurrentToken(r *http.Request) string {
	header := r.Header.Get("X-Emby-Authorization")
	const prefix = `Token="`
	value := strings.SplitN(header, prefix, 2)
	if len(value) != 2 {
		return ""
	}
	return strings.SplitN(value[1], `"`, 2)[0]
}

func (u *genConcurrentUpstream) snapshot() ([]string, []string, []genConcurrentLogout) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.tokens...), append([]string(nil), u.devices...), append([]genConcurrentLogout(nil), u.logouts...)
}

func genConcurrentRunPair(fn func() error) <-chan error {
	results := make(chan error, 2)
	go func() { results <- fn() }()
	go func() { results <- fn() }()
	return results
}

func genConcurrentSetupState(t *testing.T, app core.App, url string) UpstreamReconfigureInput {
	t.Helper()
	identity := domain.DefaultBackendClientIdentity()
	sources, err := app.FindCollectionByNameOrId(UpstreamSources)
	if err != nil {
		t.Fatal(err)
	}
	source := core.NewRecord(sources)
	for key, value := range map[string]any{
		"key": DefaultUpstreamKey, "server_id": "live-server", "server_name": "old", "server_version": "4.8",
		"backend_username": "backend", "backend_password": "old-password", "backend_user_id": "old-user", "backend_token": "old-token",
		"backend_user_agent": identity.UserAgent, "backend_authorization_client": identity.Client, "backend_authorization_device": identity.Device,
		"backend_authorization_device_id": "old-device", "backend_authorization_version": identity.Version,
	} {
		source.Set(key, value)
	}
	if err := app.Save(source); err != nil {
		t.Fatal(err)
	}
	endpoints, err := app.FindCollectionByNameOrId(UpstreamEndpoints)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := core.NewRecord(endpoints)
	endpoint.Set("source", source.Id)
	endpoint.Set("key", PrimaryEndpointKey)
	endpoint.Set("base_url", url)
	endpoint.Set("enabled", true)
	endpoint.Set("is_default", true)
	if err := app.Save(endpoint); err != nil {
		t.Fatal(err)
	}
	return UpstreamReconfigureInput{EmbyBaseURL: url, BackendUsername: "backend", BackendPassword: "new-password", AllowCreate: true}
}

func genConcurrentAssertWinner(t *testing.T, app core.App, upstream *genConcurrentUpstream, wantToken string) {
	t.Helper()
	source, err := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	if err != nil {
		t.Fatal(err)
	}
	tokens, devices, _ := upstream.snapshot()
	if len(tokens) != 2 || len(devices) != 2 || devices[0] == "" || devices[0] == devices[1] {
		t.Fatalf("fresh authentication identities: tokens=%q devices=%q", tokens, devices)
	}
	if source.GetString("backend_token") != wantToken || source.GetString("backend_authorization_device_id") == "" || source.GetString("auth_generation_id") == "" || source.GetString("backend_user_id") != "live-user" {
		t.Fatalf("winner state was not durable: token=%q device=%q generation=%q user=%q", source.GetString("backend_token"), source.GetString("backend_authorization_device_id"), source.GetString("auth_generation_id"), source.GetString("backend_user_id"))
	}
	if source.GetString("backend_authorization_device_id") != devices[0] && source.GetString("backend_authorization_device_id") != devices[1] {
		t.Fatalf("stored device was not from either winner candidate: %q", source.GetString("backend_authorization_device_id"))
	}
}

func genConcurrentAssertOnlyLoserCleanup(t *testing.T, upstream *genConcurrentUpstream, winnerToken string) {
	t.Helper()
	tokens, devices, logouts := upstream.snapshot()
	if len(logouts) != 1 {
		t.Fatalf("logout count=%d, want only losing invocation cleanup: %#v", len(logouts), logouts)
	}
	loser := 0
	if tokens[0] == winnerToken {
		loser = 1
	}
	if logouts[0].token != tokens[loser] || logouts[0].deviceID != devices[loser] || logouts[0].token == winnerToken || logouts[0].token == "old-token" {
		t.Fatalf("loser cleanup was not isolated: tokens=%q devices=%q logouts=%#v", tokens, devices, logouts)
	}
}

func TestUpstreamGenerationConcurrencySetupUpdate(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	upstream := genConcurrentNewUpstream(t, false)
	opts := genConcurrentSetupState(t, app, upstream.server.URL)
	gate := genConcurrentNewGate()
	opts.Gate = gate.wait

	results := genConcurrentRunPair(func() error {
		_, err := ReconfigureUpstream(t.Context(), app, opts)
		return err
	})
	genConcurrentWait(t, gate)
	genConcurrentRelease(gate, 2)
	err1, err2 := <-results, <-results
	if (err1 == nil) == (err2 == nil) {
		t.Fatalf("setup results = %v, %v; want one winner and one loser", err1, err2)
	}
	if !errors.Is(errors.Join(err1, err2), ErrUpstreamConflict) {
		t.Fatalf("setup results = %v, %v; want a commit conflict", err1, err2)
	}
	source, _ := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	genConcurrentAssertWinner(t, app, upstream, source.GetString("backend_token"))
	genConcurrentAssertOnlyLoserCleanup(t, upstream, source.GetString("backend_token"))
}

func TestUpstreamGenerationConcurrencyEmptyCreate(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	upstream := genConcurrentNewUpstream(t, false)
	opts := UpstreamReconfigureInput{EmbyBaseURL: upstream.server.URL, BackendUsername: "backend", BackendPassword: "password", AllowCreate: true}
	gate := genConcurrentNewGate()
	opts.Gate = gate.wait

	results := genConcurrentRunPair(func() error {
		_, err := ReconfigureUpstream(t.Context(), app, opts)
		return err
	})
	genConcurrentWait(t, gate)
	genConcurrentRelease(gate, 2)
	err1, err2 := <-results, <-results
	if (err1 == nil) == (err2 == nil) {
		t.Fatalf("empty create results = %v, %v; want one winner and one loser", err1, err2)
	}
	if !errors.Is(errors.Join(err1, err2), ErrUpstreamConflict) {
		t.Fatalf("empty create results = %v, %v; want a commit conflict", err1, err2)
	}
	if sources, _ := app.CountRecords(UpstreamSources); sources != 1 {
		t.Fatalf("source count=%d, want 1", sources)
	}
	if endpoints, _ := app.CountRecords(UpstreamEndpoints); endpoints != 1 {
		t.Fatalf("endpoint count=%d, want 1", endpoints)
	}
	source, _ := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	genConcurrentAssertWinner(t, app, upstream, source.GetString("backend_token"))
	genConcurrentAssertOnlyLoserCleanup(t, upstream, source.GetString("backend_token"))
}

func TestUpstreamGenerationConcurrencyReturnedTokenCollision(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	upstream := genConcurrentNewUpstream(t, true)
	opts := genConcurrentSetupState(t, app, upstream.server.URL)
	gate := genConcurrentNewGate()
	opts.Gate = gate.wait

	results := genConcurrentRunPair(func() error {
		_, err := ReconfigureUpstream(t.Context(), app, opts)
		return err
	})
	genConcurrentWait(t, gate)
	genConcurrentRelease(gate, 1)
	if err := <-results; err != nil {
		t.Fatalf("first create operation failed: %v", err)
	}
	genConcurrentRelease(gate, 1)
	if err := <-results; !isTokenOwnershipError(err) {
		t.Fatalf("create loser error = %v, want typed ownership error", err)
	}
	genConcurrentAssertWinner(t, app, upstream, "collision-token")
	_, _, logouts := upstream.snapshot()
	if len(logouts) != 0 {
		t.Fatalf("collision create logged out durable winner token: %#v", logouts)
	}
}
