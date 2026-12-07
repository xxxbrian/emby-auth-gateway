package controlplane

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/pocketbase/pocketbase/core"
)

type upstreamSourceLookupApp struct {
	core.App
	findSource func() (*core.Record, error)
}

func (a upstreamSourceLookupApp) FindFirstRecordByData(collection any, key string, value any) (*core.Record, error) {
	if collection == UpstreamSources && key == "key" && value == DefaultUpstreamKey {
		return a.findSource()
	}
	return a.App.FindFirstRecordByData(collection, key, value)
}

func TestRequireInvocationTokenProtectsCurrentSourceToken(t *testing.T) {
	t.Parallel()
	app, _, _ := establishedUpstream(t)
	for _, test := range []struct {
		token string
		owned bool
	}{{"old-token", false}, {"", false}, {"new-token", true}} {
		err := requireInvocationToken(app, test.token)
		if (err == nil) != test.owned || (err != nil && !isTokenOwnershipError(err)) {
			t.Errorf("token %q: error = %v, want invocation ownership = %t", test.token, err, test.owned)
		}
	}
}

func TestCurrentSourceTokenCollisionDoesNotLogout(t *testing.T) {
	t.Parallel()
	app, upstream, opts := establishedUpstream(t)
	opts.BackendUsername = "changed"
	if _, err := ReconfigureUpstream(t.Context(), app, opts); !isTokenOwnershipError(err) {
		t.Fatalf("error=%v, want ownership collision", err)
	}
	if logouts := len(upstream.loggedOut()); logouts != 0 {
		t.Fatalf("current source token was logged out %d times", logouts)
	}
}

func TestCurrentSourceOwnershipQueryFailureFailsClosed(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	var authenticated atomic.Bool
	var logouts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/System/Info/Public":
			_, _ = w.Write([]byte(`{"Id":"server"}`))
		case "/Users/AuthenticateByName":
			authenticated.Store(true)
			_, _ = w.Write([]byte(`{"AccessToken":"new-token","ServerId":"server","User":{"Id":"user"}}`))
		case "/Sessions/Logout":
			logouts.Add(1)
		}
	}))
	defer server.Close()
	lookupErr := errors.New("table not found")
	wrapped := upstreamSourceLookupApp{App: app, findSource: func() (*core.Record, error) {
		if authenticated.Load() {
			return nil, lookupErr
		}
		return app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	}}
	_, err := ReconfigureUpstream(t.Context(), wrapped, UpstreamReconfigureInput{EmbyBaseURL: server.URL, BackendUsername: "u", BackendPassword: "p", AllowCreate: true})
	if !isTokenOwnershipError(err) || !errors.Is(err, lookupErr) || logouts.Load() != 0 {
		t.Fatalf("error=%v logouts=%d", err, logouts.Load())
	}
	if sources, _ := app.CountRecords(UpstreamSources); sources != 0 {
		t.Fatalf("ownership failure wrote %d sources", sources)
	}
	if endpoints, _ := app.CountRecords(UpstreamEndpoints); endpoints != 0 {
		t.Fatalf("ownership failure wrote %d endpoints", endpoints)
	}
}

func TestPrimaryStateLoaderFailureStopsBeforeProbe(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
	}))
	defer server.Close()
	stateErr := errors.New("table not found")
	wrapped := upstreamSourceLookupApp{App: app, findSource: func() (*core.Record, error) { return nil, stateErr }}

	_, err := ReconfigureUpstream(t.Context(), wrapped, UpstreamReconfigureInput{EmbyBaseURL: server.URL, BackendUsername: "u", BackendPassword: "p", AllowCreate: true})
	if !errors.Is(err, stateErr) {
		t.Fatalf("error=%v, want preserved state loader failure", err)
	}
	if requests := requests.Load(); requests != 0 {
		t.Fatalf("requests=%d, want no upstream side effects", requests)
	}
	if sources, _ := app.CountRecords(UpstreamSources); sources != 0 {
		t.Fatalf("state loader failure wrote %d sources", sources)
	}
	if endpoints, _ := app.CountRecords(UpstreamEndpoints); endpoints != 0 {
		t.Fatalf("state loader failure wrote %d endpoints", endpoints)
	}
}
