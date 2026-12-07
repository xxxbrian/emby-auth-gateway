package pbstore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/tools/types"
	"github.com/xxxbrian/emby-auth-gateway/internal/controlplane"
	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
)

func TestUpstreamLoginFailureAdvancesSourceVersion(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	store := New(app)
	source := createUpstreamSource(t, app)
	createUpstreamEndpoint(t, app, source.Id, "primary", "http://primary.test", true)
	version := time.Date(2076, 7, 16, 12, 0, 0, 999_000_000, time.UTC)
	if _, err := app.DB().Update("upstream_sources", dbx.Params{"updated": version.Format(types.DefaultDateLayout)}, dbx.HashExp{"id": source.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	expected, err := store.LoadDefaultUpstreamRuntime(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 7, 16, 12, 0, 0, 123_456_789, time.FixedZone("offset", 3600))
	if err := store.RecordUpstreamAuthFailure(t.Context(), expected, at, "upstream authentication status 401"); err != nil {
		t.Fatal(err)
	}
	read := func() (string, string, string) {
		t.Helper()
		var updated, attemptedAt, status string
		err := app.DB().Select("updated", "last_login_at", "last_login_error").From("upstream_sources").
			Where(dbx.HashExp{"id": source.Id}).Row(&updated, &attemptedAt, &status)
		if err != nil {
			t.Fatal(err)
		}
		return updated, attemptedAt, status
	}
	updated, attemptedAt, status := read()
	if want := version.Add(time.Millisecond).Format(types.DefaultDateLayout); updated != want {
		t.Errorf("source version = %q, want %q", updated, want)
	}
	if want := at.UTC().Format(types.DefaultDateLayout); attemptedAt != want {
		t.Errorf("attempt timestamp = %q, want %q", attemptedAt, want)
	}
	if err := store.RecordUpstreamAuthFailure(t.Context(), expected, at.Add(-time.Millisecond), "stale"); !errors.Is(err, domain.ErrUpstreamAuthConflict) {
		t.Fatalf("stale failure error = %v", err)
	}
	if gotVersion, gotAt, gotStatus := read(); gotVersion != updated || gotAt != attemptedAt || gotStatus != status {
		t.Fatalf("rejected failure changed stored version or status: %q/%q/%q", gotVersion, gotAt, gotStatus)
	}
}

func TestUpstreamLoginIgnoresSupersededDefault(t *testing.T) {
	for _, name := range []string{"active waiter", "canceled waiter"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			app := newTestApp(t)
			store := &loginCASObserver{Store: New(app), result: make(chan error, 1)}
			source := createUpstreamSource(t, app)
			source.Set("backend_user_id", "user")
			source.Set("backend_token", "existing-fixture-token")
			if err := app.Save(source); err != nil {
				t.Fatal(err)
			}
			started, release := make(chan struct{}), make(chan struct{})
			logouts := make(chan string, 1)
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/Users/AuthenticateByName":
					close(started)
					select {
					case <-release:
						_, _ = io.WriteString(w, `{"AccessToken":"superseded-fixture-token","ServerId":"server","User":{"Id":"user"}}`)
					case <-r.Context().Done():
					}
				case "/Sessions/Logout":
					logouts <- r.Header.Get("X-Emby-Token")
					w.WriteHeader(http.StatusNoContent)
				case "/backup/Users/user/Items/one":
					_, _ = io.WriteString(w, `{"Id":"one"}`)
				default:
					t.Errorf("unexpected upstream request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer backend.Close()
			releaseLogin := sync.OnceFunc(func() { close(release) })
			defer releaseLogin()
			createUpstreamEndpoint(t, app, source.Id, "primary", backend.URL, true)
			backup := controlplane.EndpointUpsertInput{Key: "backup", BaseURL: backend.URL + "/backup", Enabled: true}
			added, err := controlplane.UpsertEndpoint(ctx, app, backup)
			if err != nil {
				t.Fatal(err)
			}
			before, err := store.LoadDefaultUpstreamRuntime(ctx)
			if err != nil {
				t.Fatal(err)
			}
			server := gateway.NewServer(gateway.Config{HTTPClient: backend.Client()}, store)
			waitCtx, cancelWait := context.WithCancel(ctx)
			defer cancelWait()
			done := make(chan int, 1)
			go func() {
				_, status, _ := server.AdminMediaItems(waitCtx, gateway.MediaSourceRef("server", "user"), []string{"one"}, true)
				done <- status
			}()
			select {
			case <-started:
			case status := <-done:
				t.Fatalf("request completed before login: %d", status)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			backup.ID, backup.IsDefault = added.ID, true
			if _, err := controlplane.UpsertEndpoint(ctx, app, backup); err != nil {
				t.Fatal(err)
			}
			checkWaiter := func() {
				t.Helper()
				select {
				case status := <-done:
					if status != http.StatusServiceUnavailable {
						t.Errorf("stale login request status = %d, want 503", status)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			if name == "canceled waiter" {
				cancelWait()
				checkWaiter()
			}
			releaseLogin()
			select {
			case err := <-store.result:
				if !errors.Is(err, domain.ErrUpstreamAuthConflict) {
					t.Errorf("superseded login CAS error = %v, want conflict", err)
				} else {
					select {
					case token := <-logouts:
						if token != "superseded-fixture-token" {
							t.Errorf("discarded login logged out token %q", token)
						}
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if name == "active waiter" {
				checkWaiter()
			}
			current, err := store.LoadDefaultUpstreamRuntime(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if current.Endpoints.Default().ID != backup.ID || !reflect.DeepEqual(current.Source, before.Source) {
				t.Fatal("superseded login changed the promoted configuration or credentials")
			}
		})
	}
}

type loginCASObserver struct {
	*Store
	result chan error
}

func (s *loginCASObserver) CompareAndSwapUpstreamAuth(ctx context.Context, update domain.UpstreamAuthUpdate) error {
	err := s.Store.CompareAndSwapUpstreamAuth(ctx, update)
	s.result <- err
	return err
}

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
				if err := store.CompareAndSwapUpstreamAuth(t.Context(), domain.UpstreamAuthUpdate{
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
