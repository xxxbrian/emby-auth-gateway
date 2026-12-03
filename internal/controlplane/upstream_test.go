package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbstore"
)

func newUpstreamResponder(t *testing.T, password string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/System/Info/Public":
			_, _ = w.Write([]byte(`{"Id":"server","ServerName":"Test Emby","Version":"4.8.0"}`))
		case "/Users/AuthenticateByName":
			body, _ := io.ReadAll(r.Body)
			var payload map[string]string
			_ = json.Unmarshal(body, &payload)
			if payload["Username"] != "backend" || payload["Pw"] != password {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"message":"Invalid user or password"}`))
				return
			}
			_, _ = w.Write([]byte(`{"AccessToken":"probe-token","ServerId":"server","ServerName":"Test Emby","Version":"4.8.0","User":{"Id":"backend-user"}}`))
		case "/Sessions/Logout":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func seedUpstream(t *testing.T, app core.App, baseURL, username, password string) {
	t.Helper()
	_, err := ReconfigureUpstream(context.Background(), app, UpstreamReconfigureInput{
		EmbyBaseURL:     baseURL,
		BackendUsername: username,
		BackendPassword: password,
		AllowCreate:     true,
	})
	if err != nil {
		t.Fatalf("seed upstream: %v", err)
	}
}

func TestReconfigureUpstreamEmptyPasswordReusesStored(t *testing.T) {
	app := newTestApp(t)
	server := newUpstreamResponder(t, "secret")
	defer server.Close()

	seedUpstream(t, app, server.URL, "backend", "secret")

	source, err := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	if err != nil {
		t.Fatal(err)
	}
	if source.GetString("backend_password") != "secret" {
		t.Fatalf("stored password = %q", source.GetString("backend_password"))
	}
	oldToken := source.GetString("backend_token")

	// Update with empty password should reuse stored password and re-auth successfully.
	_, err = ReconfigureUpstream(context.Background(), app, UpstreamReconfigureInput{
		EmbyBaseURL:     server.URL,
		BackendUsername: "backend",
		BackendPassword: "",
		AllowCreate:     false,
	})
	if err != nil {
		t.Fatalf("reconfigure with empty password: %v", err)
	}

	source, err = app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	if err != nil {
		t.Fatal(err)
	}
	if source.GetString("backend_password") != "secret" {
		t.Fatalf("password after reconfigure = %q, want secret", source.GetString("backend_password"))
	}
	if source.GetString("backend_token") == "" {
		t.Fatal("expected refreshed token")
	}
	// Token may be same or new depending on mock; presence is enough. No empty-auth path.
	_ = oldToken
}

func TestUpstreamPreservesBackendPasswordWhitespace(t *testing.T) {
	t.Parallel()
	for name, password := range map[string]string{
		"surrounding whitespace": " \t synthetic password \t ",
		"whitespace only":        " \t ",
	} {
		t.Run(name, func(t *testing.T) {
			app := newTestApp(t)
			server := newUpstreamResponder(t, password)
			defer server.Close()
			seedUpstream(t, app, server.URL, "backend", password)

			runtime, err := pbstore.New(app).LoadDefaultUpstreamRuntime(t.Context())
			if err != nil {
				t.Fatalf("load runtime after setup: %v", err)
			}
			if runtime.Source.BackendPassword != password {
				t.Fatal("password bytes changed between setup and runtime")
			}
			if _, _, _, _, _, err := ProbeUpstream(t.Context(), app, UpstreamReconfigureInput{
				EmbyBaseURL: server.URL, BackendUsername: "backend",
			}); err != nil {
				t.Fatalf("probe with the stored password: %v", err)
			}
		})
	}
}

func TestProbeChecksPersistedSourceFieldLimits(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, serverID, serverName, userID, token string
		wantErr                                   error
	}{
		{"server ID", strings.Repeat("s", 256), "Fixture", "user", "token", ErrUpstreamProbe},
		{"server name", "server", strings.Repeat("界", 256), "user", "token", ErrUpstreamProbe},
		{"backend user ID", "server", "Fixture", strings.Repeat("u", 81), "token", ErrUpstreamProbe},
		{"backend user ID byte limit", "server", "Fixture", strings.Repeat("界", 27), "token", ErrUpstreamProbe},
		{"access token", "server", "Fixture", "user", strings.Repeat("t", 5001), ErrUpstreamProbe},
		{"at limits", strings.Repeat("s", 255), strings.Repeat("界", 255), strings.Repeat("u", 80), strings.Repeat("t", 5000), nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/System/Info/Public":
					_ = json.NewEncoder(w).Encode(upstreamPublicInfo{ID: test.serverID})
				case "/Users/AuthenticateByName":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"AccessToken": test.token, "ServerId": test.serverID, "ServerName": test.serverName,
						"User": map[string]string{"Id": test.userID},
					})
				case "/Sessions/Logout":
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected upstream path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			_, _, _, _, _, err := ProbeUpstream(t.Context(), nil, UpstreamReconfigureInput{
				EmbyBaseURL: server.URL, BackendUsername: "backend", BackendPassword: "fixture-password",
			})
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("probe returned %v, want %v", err, test.wantErr)
			}
		})
	}
}

func TestReconfigureRejectsSameSourceEndpointCollisionBeforeProbe(t *testing.T) {
	t.Parallel()
	app := seedEndpointTestApp(t)
	var bareCalls, otherCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/System/Info/Public" {
			bareCalls.Add(1)
			http.Redirect(w, r, "/emby/web/", http.StatusPermanentRedirect)
			return
		}
		otherCalls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	if _, err := UpsertEndpoint(t.Context(), app, EndpointUpsertInput{
		Key: "secondary", BaseURL: server.URL + "/emby", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		suffix string
		want   int32
	}{
		{"/emby/", 0},
		{"", 1},
	} {
		_, err := ReconfigureUpstream(t.Context(), app, UpstreamReconfigureInput{
			EmbyBaseURL: server.URL + test.suffix, BackendUsername: "backend", BackendPassword: "synthetic password",
		})
		if !errors.Is(err, ErrEndpointInvalid) || bareCalls.Load() != test.want || otherCalls.Load() != 0 {
			t.Errorf("reconfigure %q: error = %v, bare calls = %d, other calls = %d, want collision before contacting /emby", test.suffix, err, bareCalls.Load(), otherCalls.Load())
		}
	}
}

func TestProbeSuffixRetryRequiresTypedOutcome(t *testing.T) {
	t.Parallel()
	if got := embyBaseRetryURL("http://127.0.0.1:12345", errors.New("transport failure mentions 308 and invalid JSON")); got != "" {
		t.Fatalf("retry URL = %q for an unrelated error", got)
	}
}

func TestProbeSuffixRetryKeepsStoredPasswordAtConfiguredBase(t *testing.T) {
	t.Parallel()
	for _, redirect := range []bool{true, false} {
		name := "html"
		if redirect {
			name = "redirect"
		}
		t.Run(name, func(t *testing.T) {
			app := seedEndpointTestApp(t)
			var logins atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/System/Info/Public":
					if redirect {
						http.Redirect(w, r, "/emby/web/", http.StatusPermanentRedirect)
					} else {
						_, _ = io.WriteString(w, "<html>local fixture</html>")
					}
				case "/emby/System/Info/Public":
					_, _ = io.WriteString(w, `{"Id":"server"}`)
				case "/emby/Users/AuthenticateByName":
					logins.Add(1)
					_, _ = io.WriteString(w, `{"AccessToken":"fixture-token","ServerId":"server","User":{"Id":"backend-user"}}`)
				case "/emby/Sessions/Logout":
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			primary := endpointByKey(t, app, "primary")
			if _, err := UpsertEndpoint(t.Context(), app, EndpointUpsertInput{
				ID: primary.ID, Key: primary.Key, BaseURL: server.URL, Enabled: true, IsDefault: true,
			}); err != nil {
				t.Fatal(err)
			}
			input := UpstreamReconfigureInput{EmbyBaseURL: server.URL, BackendUsername: "backend"}
			if _, _, _, _, _, err := ProbeUpstream(t.Context(), app, input); err == nil || logins.Load() != 0 {
				t.Errorf("probe with stored password = %v, logins = %d, want refusal before authentication", err, logins.Load())
			}
			if _, err := ReconfigureUpstream(t.Context(), app, input); err == nil || logins.Load() != 0 {
				t.Errorf("reconfigure with stored password = %v, logins = %d, want refusal before authentication", err, logins.Load())
			}
			input.BackendPassword = "explicit fixture password"
			before := logins.Load()
			if serverID, _, _, _, _, err := ProbeUpstream(t.Context(), app, input); err != nil || serverID != "server" || logins.Load() != before+1 {
				t.Fatalf("explicit probe server = %q, err = %v, logins = %d, want one new login", serverID, err, logins.Load()-before)
			}
		})
	}
}

func TestReconfigureUpstreamEmptyPasswordWithoutSourceFails(t *testing.T) {
	app := newTestApp(t)
	server := newUpstreamResponder(t, "secret")
	defer server.Close()

	_, err := ReconfigureUpstream(context.Background(), app, UpstreamReconfigureInput{
		EmbyBaseURL:     server.URL,
		BackendUsername: "backend",
		BackendPassword: "",
		AllowCreate:     true,
	})
	if err == nil {
		t.Fatal("expected error when creating without password")
	}
	if !strings.Contains(err.Error(), "password") {
		t.Fatalf("error = %v, want password required", err)
	}
}

func TestProbeUpstreamFailsOnBadPassword(t *testing.T) {
	server := newUpstreamResponder(t, "correct")
	defer server.Close()

	_, _, _, _, _, err := ProbeUpstream(context.Background(), nil, UpstreamReconfigureInput{
		EmbyBaseURL:     server.URL,
		BackendUsername: "backend",
		BackendPassword: "wrong",
	})
	if err == nil {
		t.Fatal("expected probe failure for bad password")
	}
	if !strings.Contains(err.Error(), "authentication") && !strings.Contains(err.Error(), "401") && !strings.Contains(err.Error(), "status") {
		// Accept any auth failure wording from UpstreamRequest.
		if !strings.Contains(strings.ToLower(err.Error()), "auth") && !strings.Contains(err.Error(), "unexpected HTTP") {
			t.Fatalf("unexpected error: %v", err)
		}
	}
}

func TestProbeUpstreamSuccessReturnsIdentityWithoutToken(t *testing.T) {
	server := newUpstreamResponder(t, "correct")
	defer server.Close()

	serverID, name, version, userID, latency, err := ProbeUpstream(context.Background(), nil, UpstreamReconfigureInput{
		EmbyBaseURL:     server.URL,
		BackendUsername: "backend",
		BackendPassword: "correct",
	})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if serverID != "server" {
		t.Fatalf("server_id = %q", serverID)
	}
	if name != "Test Emby" {
		t.Fatalf("name = %q", name)
	}
	if version != "4.8.0" {
		t.Fatalf("version = %q", version)
	}
	if userID != "backend-user" {
		t.Fatalf("backend_user_id = %q", userID)
	}
	if latency < 0 {
		t.Fatalf("latency = %d", latency)
	}
}

func TestProbeUpstreamRequiresPassword(t *testing.T) {
	_, _, _, _, _, err := ProbeUpstream(context.Background(), nil, UpstreamReconfigureInput{
		EmbyBaseURL:     "http://example.test",
		BackendUsername: "backend",
		BackendPassword: "",
	})
	if err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("error = %v", err)
	}
}

func TestProbeUpstreamEmptyPasswordReusesStored(t *testing.T) {
	app := newTestApp(t)
	server := newUpstreamResponder(t, "secret")
	defer server.Close()

	seedUpstream(t, app, server.URL, "backend", "secret")

	serverID, name, version, userID, _, err := ProbeUpstream(context.Background(), app, UpstreamReconfigureInput{
		EmbyBaseURL:     server.URL,
		BackendUsername: "backend",
		BackendPassword: "",
	})
	if err != nil {
		t.Fatalf("probe with empty password: %v", err)
	}
	if serverID != "server" || name != "Test Emby" || version != "4.8.0" || userID != "backend-user" {
		t.Fatalf("unexpected probe identity: id=%q name=%q ver=%q user=%q", serverID, name, version, userID)
	}
}

func TestProbeUpstreamEmptyPasswordWithoutSourceFails(t *testing.T) {
	app := newTestApp(t)
	_, _, _, _, _, err := ProbeUpstream(context.Background(), app, UpstreamReconfigureInput{
		EmbyBaseURL:     "http://example.test",
		BackendUsername: "backend",
		BackendPassword: "",
	})
	if err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("error = %v", err)
	}
}

func TestProbeUpstreamEmptyPasswordRejectsDifferentURL(t *testing.T) {
	app := newTestApp(t)
	server := newUpstreamResponder(t, "secret")
	defer server.Close()
	seedUpstream(t, app, server.URL, "backend", "secret")

	// Attacker-controlled URL must not receive the stored password via blank reuse.
	_, _, _, _, _, err := ProbeUpstream(context.Background(), app, UpstreamReconfigureInput{
		EmbyBaseURL:     "http://attacker.example",
		BackendUsername: "backend",
		BackendPassword: "",
	})
	if err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("error = %v, want password required for non-configured URL", err)
	}

	// Same host with different path must also require an explicit password.
	_, _, _, _, _, err = ProbeUpstream(context.Background(), app, UpstreamReconfigureInput{
		EmbyBaseURL:     strings.TrimRight(server.URL, "/") + "/emby",
		BackendUsername: "backend",
		BackendPassword: "",
	})
	if err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("error = %v, want password required for path-mismatched URL", err)
	}
}
