package pbstore

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
)

func TestUpstreamLoginFailureStatusCAS(t *testing.T) {
	for _, name := range []string{"record and clear", "newer login", "changed default endpoint"} {
		t.Run(name, func(t *testing.T) {
			app := newTestApp(t)
			store := New(app)
			source := createUpstreamSource(t, app)
			source.Set("backend_user_id", "user")
			source.Set("backend_token", "old-fixture-token")
			if err := app.Save(source); err != nil {
				t.Fatal(err)
			}
			started, release := make(chan struct{}), make(chan struct{})
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/Users/AuthenticateByName":
					body, _ := io.ReadAll(r.Body)
					if strings.Contains(string(body), "replacement-fixture-password") {
						_, _ = io.WriteString(w, `{"AccessToken":"new-fixture-token","ServerId":"server","User":{"Id":"user"}}`)
						return
					}
					if name != "record and clear" {
						close(started)
						select {
						case <-release:
						case <-r.Context().Done():
							return
						}
					}
					http.Error(w, "old-fixture-token and fixture credentials rejected", http.StatusUnauthorized)
				case "/Users/user/Items/one":
					_, _ = io.WriteString(w, `{"Id":"one"}`)
				default:
					t.Errorf("unexpected upstream request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(backend.Close)
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
			})
			endpoint := createUpstreamEndpoint(t, app, source.Id, "primary", backend.URL, true)
			server := gateway.NewServer(gateway.Config{HTTPClient: backend.Client()}, store)
			before, err := store.LoadDefaultUpstreamRuntime(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			read := func() int {
				_, status, _ := server.AdminMediaItems(t.Context(), gateway.MediaSourceRef("server", "user"), []string{"one"}, true)
				return status
			}
			if name == "record and clear" {
				start := time.Now().Truncate(time.Millisecond)
				if status := read(); status != http.StatusServiceUnavailable {
					t.Fatalf("failed login status = %d", status)
				}
				failed, err := store.LoadDefaultUpstreamRuntime(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				at, message := failed.Source.LastLoginAt, failed.Source.LastLoginError
				if at == nil || at.Before(start) || at.After(time.Now()) || !strings.Contains(message, "401") || strings.Contains(message, "fixture") {
					t.Fatalf("failed login status and timestamp = %q, %v", message, at)
				}
				want := before.Source
				want.LastLoginAt, want.LastLoginError = at, message
				if !reflect.DeepEqual(failed.Source, want) {
					t.Fatal("failed login changed stored authentication")
				}
				if _, err := app.DB().Update("upstream_sources", dbx.Params{"backend_password": "replacement-fixture-password"}, dbx.HashExp{"id": source.Id}).Execute(); err != nil {
					t.Fatal(err)
				}
				if status := read(); status != http.StatusOK {
					t.Fatalf("replacement login status = %d", status)
				}
				current, err := store.LoadDefaultUpstreamRuntime(t.Context())
				if err != nil || current.Source.LastLoginError != "" || current.Source.BackendToken != "new-fixture-token" || !current.Source.LastLoginAt.Equal(*current.Source.TokenUpdatedAt) {
					t.Fatalf("replacement login failed to clear its status: %v", err)
				}
				return
			}
			done := make(chan int, 1)
			go func() { done <- read() }()
			select {
			case <-started:
			case status := <-done:
				t.Fatalf("request finished before login: %d", status)
			}
			want := before.Source
			if name == "newer login" {
				at := time.Now().UTC().Truncate(time.Millisecond)
				if err := store.CompareAndSwapUpstreamAuth(t.Context(), gateway.UpstreamAuthUpdate{
					SourceID: source.Id, GenerationID: "winner", DeviceID: "winner-device",
					BackendUserID: "user", BackendToken: "winner-fixture-token", AuthenticatedAt: at,
				}); err != nil {
					t.Fatal(err)
				}
				want.AuthGenerationID, want.BackendToken, want.ClientIdentity.DeviceID = "winner", "winner-fixture-token", "winner-device"
				want.LastLoginAt, want.TokenUpdatedAt = &at, &at
			} else {
				endpoint.Set("base_url", backend.URL+"/replacement")
				if err := app.Save(endpoint); err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			<-done
			current, err := store.LoadDefaultUpstreamRuntime(t.Context())
			if err != nil || !reflect.DeepEqual(current.Source, want) {
				t.Fatalf("stale login failure changed the active source: %v", err)
			}
		})
	}
}
