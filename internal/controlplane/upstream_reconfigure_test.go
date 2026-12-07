package controlplane

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

type reconfigureTestUpstream struct {
	*httptest.Server
	mu      sync.Mutex
	token   string
	logouts []string
}

func newReconfigureTestUpstream(t *testing.T, token string, logoutStatus int) *reconfigureTestUpstream {
	t.Helper()
	upstream := &reconfigureTestUpstream{token: token}
	upstream.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream.mu.Lock()
		defer upstream.mu.Unlock()
		switch r.URL.Path {
		case "/System/Info/Public":
			_, _ = w.Write([]byte(`{"Id":"server"}`))
		case "/Users/AuthenticateByName":
			_, _ = w.Write([]byte(`{"AccessToken":"` + upstream.token + `","ServerId":"server","User":{"Id":"user"}}`))
		case "/Sessions/Logout":
			upstream.logouts = append(upstream.logouts, domain.ParseEmbyAuthHeader(r.Header.Get("X-Emby-Authorization")).Token)
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(logoutStatus)
		}
	}))
	t.Cleanup(upstream.Close)
	return upstream
}

func (u *reconfigureTestUpstream) setToken(token string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.token = token
}

func (u *reconfigureTestUpstream) loggedOut() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.logouts...)
}

func establishedUpstream(t *testing.T) (core.App, *reconfigureTestUpstream, UpstreamReconfigureInput) {
	t.Helper()
	app := newTestApp(t)
	upstream := newReconfigureTestUpstream(t, "old-token", http.StatusNoContent)
	input := UpstreamReconfigureInput{EmbyBaseURL: upstream.URL, BackendUsername: "u", BackendPassword: "p", AllowCreate: true}
	if _, err := ReconfigureUpstream(t.Context(), app, input); err != nil {
		t.Fatal(err)
	}
	return app, upstream, input
}

func TestUpstreamCreateProbesAndPersistsThenNoops(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("User-Agent") == "" || !strings.Contains(r.Header.Get("X-Emby-Authorization"), "DeviceId=") {
			t.Errorf("missing identity headers: %#v", r.Header)
		}
		switch r.URL.Path {
		case "/emby/System/Info/Public":
			if r.Method != http.MethodGet || strings.Contains(r.Header.Get("X-Emby-Authorization"), "Token=") {
				t.Errorf("public request was not tokenless")
			}
			_, _ = w.Write([]byte(`{"Id":"server-id","ServerName":"Emby","Version":"4.9"}`))
		case "/emby/Users/AuthenticateByName":
			if r.Method != http.MethodPost {
				t.Errorf("auth method = %s", r.Method)
			}
			_, _ = w.Write([]byte(`{"AccessToken":"token","ServerId":"server-id","User":{"Id":"backend-user"}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	opts := UpstreamReconfigureInput{EmbyBaseURL: server.URL + "/emby/", BackendUsername: "backend", BackendPassword: "secret", AllowCreate: true}
	if _, err := ReconfigureUpstream(t.Context(), app, opts); err != nil {
		t.Fatalf("create upstream: %v", err)
	}
	source, err := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	if err != nil {
		t.Fatal(err)
	}
	if source.GetString("backend_token") != "token" || source.GetString("backend_user_id") != "backend-user" || source.GetString("backend_authorization_device_id") == "" {
		t.Fatalf("source was not fully persisted: %#v", source)
	}
	endpoint, err := app.FindFirstRecordByData(UpstreamEndpoints, "source", source.Id)
	if err != nil || endpoint.GetString("base_url") != server.URL+"/emby" || endpoint.GetString("key") != PrimaryEndpointKey || !endpoint.GetBool("enabled") || !endpoint.GetBool("is_default") {
		t.Fatalf("endpoint persistence: %#v, %v", endpoint, err)
	}
	deviceID := source.GetString("backend_authorization_device_id")
	if _, err := ReconfigureUpstream(t.Context(), app, opts); err != nil {
		t.Fatalf("noop upstream: %v", err)
	}
	if requests := requests.Load(); requests != 3 {
		t.Fatalf("no-op must make only the public namespace probe: %d", requests)
	}
	source, _ = app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	if source.GetString("backend_authorization_device_id") != deviceID {
		t.Fatal("device ID changed on no-op")
	}
}

func TestUpstreamCreateRejectsPublicIDBeforeAuthentication(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Users/AuthenticateByName" {
			t.Error("authentication ran after public server ID mismatch")
		}
		_, _ = w.Write([]byte(`{"Id":"new-server"}`))
	}))
	defer server.Close()
	sources, _ := app.FindCollectionByNameOrId(UpstreamSources)
	source := core.NewRecord(sources)
	for key, value := range map[string]any{"key": DefaultUpstreamKey, "server_id": "old-server", "backend_username": "u", "backend_password": "p", "backend_user_agent": "ua", "backend_authorization_client": "c", "backend_authorization_device": "d", "backend_authorization_device_id": "device", "backend_authorization_version": "v"} {
		source.Set(key, value)
	}
	if err := app.Save(source); err != nil {
		t.Fatal(err)
	}
	endpoints, _ := app.FindCollectionByNameOrId(UpstreamEndpoints)
	endpoint := core.NewRecord(endpoints)
	endpoint.Set("source", source.Id)
	endpoint.Set("key", PrimaryEndpointKey)
	endpoint.Set("base_url", server.URL)
	endpoint.Set("enabled", true)
	endpoint.Set("is_default", true)
	if err := app.Save(endpoint); err != nil {
		t.Fatal(err)
	}
	if _, err := ReconfigureUpstream(t.Context(), app, UpstreamReconfigureInput{EmbyBaseURL: server.URL, BackendUsername: "u", BackendPassword: "p", BackendUserAgent: "ua", BackendAuthorizationClient: "c", BackendAuthorizationDevice: "d", BackendAuthorizationVersion: "v"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("server replacement was accepted")
	}
}

func TestNormalizeUpstreamURL(t *testing.T) {
	for _, test := range []struct {
		raw, want string
		valid     bool
	}{
		{"https://emby.example.com/emby///", "https://emby.example.com/emby", true},
		{"http://emby.example.com", "http://emby.example.com", true},
		{"/relative", "", false}, {"ftp://emby.example.com", "", false}, {"https://u:p@emby.example.com", "", false}, {"https://emby.example.com/?x=1", "", false}, {"https://emby.example.com/#x", "", false}, {"https://", "", false},
	} {
		got, err := NormalizeUpstreamURL(test.raw)
		if test.valid != (err == nil) || got != test.want {
			t.Errorf("normalizeUpstreamURL(%q) = %q, %v", test.raw, got, err)
		}
	}
}

func TestUpstreamCreateLogsOutPartialAuthenticationTokens(t *testing.T) {
	for name, auth := range map[string]string{
		"missing server":     `{"AccessToken":"new-token","User":{"Id":"user"}}`,
		"whitespace server":  `{"AccessToken":"new-token","ServerId":" ","User":{"Id":"user"}}`,
		"missing user":       `{"AccessToken":"new-token","ServerId":"server"}`,
		"whitespace user":    `{"AccessToken":"new-token","ServerId":"server","User":{"Id":" "}}`,
		"server mismatch":    `{"AccessToken":"new-token","ServerId":"other","User":{"Id":"user"}}`,
		"whitespace token":   `{"AccessToken":" new-token ","ServerId":"server","User":{"Id":"user"}}`,
		"wrong type server":  `{"AccessToken":"new-token","ServerId":1,"User":{"Id":"user"}}`,
		"wrong type user id": `{"AccessToken":"new-token","ServerId":"server","User":{"Id":1}}`,
		"malformed user":     `{"AccessToken":"new-token","ServerId":"server","User":"bad"}`,
	} {
		t.Run(name, func(t *testing.T) {
			var logout atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/System/Info/Public":
					_, _ = w.Write([]byte(`{"Id":"server"}`))
				case "/Users/AuthenticateByName":
					_, _ = w.Write([]byte(auth))
				case "/Sessions/Logout":
					logout.Add(1)
					if got := r.Header.Get("X-Emby-Authorization"); !strings.Contains(got, "Token=") {
						t.Error("logout omitted token")
					}
				default:
					t.Errorf("unexpected %s", r.URL.Path)
				}
			}))
			defer server.Close()
			_, err := ReconfigureUpstream(t.Context(), newTestApp(t), UpstreamReconfigureInput{EmbyBaseURL: server.URL, BackendUsername: "u", BackendPassword: "p", AllowCreate: true})
			if !errors.Is(err, ErrUpstreamProbe) || logout.Load() != 1 {
				t.Fatalf("err=%v logout=%d", err, logout.Load())
			}
		})
	}
}

func TestUpstreamCreateCancellationAfterAuthDoesNotWriteAndCleansToken(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var authenticated atomic.Bool
	var logout atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/System/Info/Public":
			_, _ = w.Write([]byte(`{"Id":"server"}`))
		case "/Users/AuthenticateByName":
			authenticated.Store(true)
			_, _ = w.Write([]byte(`{"AccessToken":"new-token","ServerId":"server","User":{"Id":"user"}}`))
		case "/Sessions/Logout":
			logout.Add(1)
		}
	}))
	defer server.Close()
	wrapped := upstreamSourceLookupApp{App: app, findSource: func() (*core.Record, error) {
		if authenticated.Load() {
			cancel()
		}
		return app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	}}
	input := UpstreamReconfigureInput{
		EmbyBaseURL: server.URL, BackendUsername: "u", BackendPassword: "p", AllowCreate: true,
		Gate: func(context.Context) (func(bool), error) {
			t.Error("gate acquired after probe cancellation")
			return nil, nil
		},
	}
	_, err := ReconfigureUpstream(ctx, wrapped, input)
	if !errors.Is(err, context.Canceled) || logout.Load() != 1 {
		t.Fatalf("err=%v logout=%d", err, logout.Load())
	}
	if count, _ := app.CountRecords(UpstreamSources); count != 0 {
		t.Fatalf("cancelled setup wrote %d source records", count)
	}
}

func TestLogoutAcceptsEmptySuccessBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()
	token := upstreamToken{baseURL: server.URL, deviceID: "device", userID: "user", token: "token"}
	if err := token.logout(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestUpstreamCreateAuthRequestExactBodyAndPublicFallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/System/Info/Public":
			_, _ = w.Write([]byte(`{"Id":"","ServerId":"server"}`))
		case "/Users/AuthenticateByName":
			body, _ := io.ReadAll(r.Body)
			if string(body) != `{"Pw":"p","Username":"u"}` {
				t.Errorf("auth body = %s", body)
			}
			if strings.Contains(r.Header.Get("X-Emby-Authorization"), "Token=") {
				t.Error("auth was not tokenless")
			}
			_, _ = w.Write([]byte(`{"AccessToken":"token","ServerId":" server ","User":{"Id":"user"}}`))
		}
	}))
	defer server.Close()
	if _, err := ReconfigureUpstream(t.Context(), newTestApp(t), UpstreamReconfigureInput{EmbyBaseURL: server.URL, BackendUsername: "u", BackendPassword: "p", AllowCreate: true}); err != nil {
		t.Fatal(err)
	}
}

func TestUpstreamFingerprintIsTypedAndIncludesEndpointRelation(t *testing.T) {
	app := newTestApp(t)
	sources, _ := app.FindCollectionByNameOrId(UpstreamSources)
	endpoints, _ := app.FindCollectionByNameOrId(UpstreamEndpoints)
	source := core.NewRecord(sources)
	source.Id = "source"
	source.Set("backend_username", "left\x00right\x01value")
	endpoint := core.NewRecord(endpoints)
	endpoint.Id = "endpoint"
	endpoint.Set("source", "source")
	endpoint.Set("key", "primary")
	endpoint.Set("base_url", "https://emby.example.com")
	first := upstreamFingerprint(UpstreamState{Source: source, AllEndpoints: []*core.Record{endpoint}})
	source.Set("backend_username", "left")
	source.Set("backend_password", "right\x01value")
	second := upstreamFingerprint(UpstreamState{Source: source, AllEndpoints: []*core.Record{endpoint}})
	if first == second {
		t.Fatal("control-character field drift was not detected")
	}
	source.Set("backend_username", "left\x00right\x01value")
	endpoint.Set("source", "other-source")
	if first == upstreamFingerprint(UpstreamState{Source: source, AllEndpoints: []*core.Record{endpoint}}) {
		t.Fatal("endpoint source relation drift was not detected")
	}
}

func TestUpstreamCreateUpdateTriggersRotateAuthTuple(t *testing.T) {
	for _, change := range []string{"url", "username", "password", "user-agent", "client", "device", "version", "missing-token", "missing-user"} {
		t.Run(change, func(t *testing.T) {
			app := newTestApp(t)
			var probes, auths atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/System/Info/Public", "/alternate/System/Info/Public":
					probes.Add(1)
					_, _ = w.Write([]byte(`{"Id":"server"}`))
				case "/Users/AuthenticateByName", "/alternate/Users/AuthenticateByName":
					probes.Add(1)
					token := "initial-token"
					if auths.Add(1) > 1 {
						token = "new-token"
					}
					_, _ = w.Write([]byte(`{"AccessToken":"` + token + `","ServerId":"server","User":{"Id":"user"}}`))
				case "/Sessions/Logout", "/alternate/Sessions/Logout":
				}
			}))
			defer server.Close()
			opts := UpstreamReconfigureInput{EmbyBaseURL: server.URL, BackendUsername: "u", BackendPassword: "p", AllowCreate: true}
			if _, err := ReconfigureUpstream(t.Context(), app, opts); err != nil {
				t.Fatal(err)
			}
			source, _ := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
			deviceID := source.GetString("backend_authorization_device_id")
			switch change {
			case "url":
				opts.EmbyBaseURL += "/alternate"
			case "username":
				opts.BackendUsername = "other"
			case "password":
				opts.BackendPassword = "other"
			case "user-agent":
				opts.BackendUserAgent = "other/1"
			case "client":
				opts.BackendAuthorizationClient = "other"
			case "device":
				opts.BackendAuthorizationDevice = "other"
			case "version":
				opts.BackendAuthorizationVersion = "2"
			case "missing-token":
				source.Set("backend_token", "")
				_ = app.Save(source)
			case "missing-user":
				source.Set("backend_user_id", "")
				_ = app.Save(source)
			}
			probes.Store(0)
			if _, err := ReconfigureUpstream(t.Context(), app, opts); err != nil {
				t.Fatal(err)
			}
			if probes := probes.Load(); probes != 2 {
				t.Fatalf("trigger %s probes=%d", change, probes)
			}
			source, _ = app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
			if source.GetString("backend_authorization_device_id") == deviceID || source.GetString("auth_generation_id") == "" || source.GetString("backend_token") != "new-token" || source.GetString("backend_user_id") != "user" {
				t.Fatalf("trigger %s did not preserve/refresh source", change)
			}
		})
	}
}

func TestUpstreamCreateCancellationDuringTransactionRollsBack(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := newReconfigureTestUpstream(t, "new-token", http.StatusNoContent)
	app.OnRecordCreateExecute(UpstreamSources).BindFunc(func(event *core.RecordEvent) error {
		if err := event.Next(); err != nil {
			return err
		}
		cancel()
		return nil
	})
	if _, err := ReconfigureUpstream(ctx, app, UpstreamReconfigureInput{EmbyBaseURL: server.URL, BackendUsername: "u", BackendPassword: "p", AllowCreate: true}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled transaction error = %v", err)
	}
	if count, _ := app.CountRecords(UpstreamSources); count != 0 {
		t.Fatalf("source save was not rolled back: %d", count)
	}
	if count, _ := app.CountRecords(UpstreamEndpoints); count != 0 {
		t.Fatalf("endpoint save was not rolled back: %d", count)
	}
	if tokens := strings.Join(server.loggedOut(), ","); tokens != "new-token" {
		t.Fatalf("detached cleanup tokens = %q, want only new-token", tokens)
	}
}

func TestUpstreamCreateRejectsSourceAndEndpointFingerprintDriftAndCleansNewToken(t *testing.T) {
	for _, mutate := range []string{"source", "endpoint"} {
		t.Run(mutate, func(t *testing.T) {
			app, upstream, opts := establishedUpstream(t)
			opts.BackendUsername = "changed"
			source, _ := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
			endpoint, _ := app.FindFirstRecordByData(UpstreamEndpoints, "source", source.Id)
			upstream.setToken("new-token")
			opts.Gate = func(context.Context) (func(bool), error) {
				if mutate == "source" {
					source.Set("backend_password", "concurrent")
					return nil, app.Save(source)
				}
				endpoint.Set("key", "concurrent")
				return nil, app.Save(endpoint)
			}
			if _, err := ReconfigureUpstream(t.Context(), app, opts); !errors.Is(err, ErrUpstreamConflict) {
				t.Fatalf("fingerprint drift error = %v, want upstream conflict", err)
			}
			updatedSource, _ := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
			updatedEndpoint, _ := app.FindFirstRecordByData(UpstreamEndpoints, "source", source.Id)
			if updatedSource.GetString("backend_token") != "old-token" || (mutate == "source" && updatedSource.GetString("backend_password") != "concurrent") || (mutate == "endpoint" && updatedEndpoint.GetString("key") != "concurrent") {
				t.Fatal("concurrent singleton state was overwritten")
			}
			if tokens := strings.Join(upstream.loggedOut(), ","); tokens != "new-token" {
				t.Fatalf("cleanup tokens = %q, want only new-token", tokens)
			}
		})
	}
}

func TestUpstreamCreateEndpointSaveFailureRollsBackAndCleansNewToken(t *testing.T) {
	app, upstream, opts := establishedUpstream(t)
	opts.BackendUsername = "changed"
	source, _ := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	endpoint, _ := app.FindFirstRecordByData(UpstreamEndpoints, "source", source.Id)
	beforeSource, beforeEndpoint := source.GetString("backend_token"), endpoint.GetString("base_url")
	upstream.setToken("new-token")
	saveErr := errors.New("endpoint save failed")
	app.OnRecordUpdateExecute(UpstreamEndpoints).Bind(&hook.Handler[*core.RecordEvent]{Priority: 999999, Func: func(*core.RecordEvent) error { return saveErr }})
	if _, err := ReconfigureUpstream(t.Context(), app, opts); !errors.Is(err, saveErr) {
		t.Fatalf("endpoint failure error = %v, want %v", err, saveErr)
	}
	source, _ = app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	endpoint, _ = app.FindFirstRecordByData(UpstreamEndpoints, "source", source.Id)
	if source.GetString("backend_token") != beforeSource || endpoint.GetString("base_url") != beforeEndpoint || strings.Join(upstream.loggedOut(), ",") != "new-token" {
		t.Fatal("failed transaction did not fully roll back and clean new token")
	}
}

func TestUpstreamCreateOldTokenCleanupFailuresAreNonFatal(t *testing.T) {
	for mode, status := range map[string]int{"redirect": http.StatusFound, "status": http.StatusBadGateway, "transport": http.StatusNoContent} {
		t.Run(mode, func(t *testing.T) {
			app := newTestApp(t)
			oldServer := newReconfigureTestUpstream(t, "old-token", status)
			newServer := newReconfigureTestUpstream(t, "new-token", http.StatusNoContent)
			opts := UpstreamReconfigureInput{EmbyBaseURL: oldServer.URL, BackendUsername: "u", BackendPassword: "p", AllowCreate: true}
			if _, err := ReconfigureUpstream(t.Context(), app, opts); err != nil {
				t.Fatal(err)
			}
			if mode == "transport" {
				oldServer.Close()
			}
			opts.EmbyBaseURL, opts.BackendUsername = newServer.URL, "changed"
			if result, err := ReconfigureUpstream(t.Context(), app, opts); err != nil || result.CleanupWarning != "could not log out the replaced upstream token" {
				t.Fatalf("reconfigure result = %+v, error = %v, want only a cleanup warning", result, err)
			}
			source, _ := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
			if source.GetString("backend_token") != "new-token" {
				t.Fatal("cleanup failure rolled back committed token")
			}
		})
	}
}
