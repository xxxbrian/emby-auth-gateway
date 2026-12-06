package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminapi"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminauth"
	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
)

func TestGatewayShutdownKeepsResourcesOpenOnMissedJoin(t *testing.T) {
	app := pocketbase.NewWithConfig(pocketbase.Config{DefaultDataDir: t.TempDir()})
	if err := app.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.ClearBootstrap() })
	db := app.ConcurrentDB()

	synctest.Test(t, func(t *testing.T) {
		runtime := bindGatewayRuntime(app)
		if err := runtime.beginStartup(); err != nil {
			t.Fatal(err)
		}
		close(runtime.startup)
		runtime.emitter = observe.NewEmitter(1)
		defer runtime.emitter.Close()
		if !runtime.enter() {
			t.Fatal("producer was not admitted")
		}
		release, queried := make(chan struct{}), make(chan error, 1)
		go func() {
			defer runtime.work.Done()
			<-release
			var value int
			queried <- db.NewQuery("SELECT 1").Row(&value)
		}()
		defer func() {
			close(release)
			if err := <-queried; err != nil {
				t.Errorf("producer could not use PocketBase after the missed join: %v", err)
			}
		}()
		nextCalled := false
		app.OnTerminate().BindFunc(func(event *core.TerminateEvent) error {
			nextCalled = true
			return event.Next()
		})

		started := time.Now()
		err := terminate(app)
		if elapsed := time.Since(started); !errors.Is(err, context.DeadlineExceeded) || elapsed != workerShutdownLimit {
			t.Errorf("termination returned %v after %s, want deadline after %s", err, elapsed, workerShutdownLimit)
		}
		if nextCalled || !app.IsBootstrapped() {
			t.Errorf("terminate advanced = %t, PocketBase bootstrapped = %t", nextCalled, app.IsBootstrapped())
		}
		if !runtime.emitter.TryEmit(observe.Event{}) {
			t.Error("emitter closed before the producer joined")
		}
	})
}

func TestGatewayShutdownPersistsImmediateRequest(t *testing.T) {
	t.Setenv(mediaBufferEnabledEnv, "false")
	t.Setenv("GATEWAY_AUDIO_TRANSCODING_ENABLED", "false")
	t.Setenv("GATEWAY_WEB_SUBTITLES_ENABLED", "false")
	t.Setenv("GATEWAY_WEB_ASSETS_DIR", "")
	app := newProductionGatewayApp(t)
	t.Cleanup(func() { _ = terminate(app) })
	event := newLifecycleServeEvent(t, app)
	if err := app.OnServe().Trigger(event, func(event *core.ServeEvent) error {
		var err error
		event.Server.Handler, err = event.Router.BuildMux()
		return err
	}); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/emby/Items", nil)
	event.Server.Handler.ServeHTTP(httptest.NewRecorder(), request)
	if event.Server.BaseContext == nil {
		t.Fatal("server has no shutdown context")
	}
	ctx, cancel := context.WithCancel(event.Server.BaseContext(nil))
	defer cancel()
	live := httptest.NewRequestWithContext(ctx, http.MethodGet, "/admin/api/v1/live", nil)
	live.AddCookie(lifecycleAdminCookie(t, app, event.Server.Handler))
	writer := &shutdownSSEWriter{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		event.Server.Handler.ServeHTTP(writer, live)
	}()
	select {
	case <-writer.flushed:
	case <-done:
		t.Fatalf("live exited before first frame: %d %s", writer.Code, writer.Body.String())
	case <-time.After(3 * time.Second):
		t.Fatal("live first frame timed out")
	}

	if err := terminate(app); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("live SSE handler did not exit during termination")
	}
	response := httptest.NewRecorder()
	event.Server.Handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("request after shutdown = %d, want 503", response.Code)
	}
	reopened := newGatewayApp()
	if err := reopened.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.ClearBootstrap() })
	var requests int
	if err := reopened.DB().NewQuery("SELECT coalesce(sum(requests), 0) FROM metric_rollups WHERE resolution = '1m'").Row(&requests); err != nil {
		t.Fatal(err)
	}
	if requests != 1 {
		t.Fatalf("requests after shutdown and reopen = %d, want 1", requests)
	}
}

func TestGatewayFailedStartupClosesWebRoot(t *testing.T) {
	t.Setenv(mediaBufferEnabledEnv, "false")
	t.Setenv("GATEWAY_AUDIO_TRANSCODING_ENABLED", "false")
	t.Setenv("GATEWAY_WEB_SUBTITLES_ENABLED", "false")
	t.Setenv("GATEWAY_WEB_ASSETS_DIR", writeReadyWebAssets(t))
	app := newProductionGatewayApp(t)
	t.Cleanup(func() { _ = terminate(app) })
	event := newLifecycleServeEvent(t, app)
	startupErr := errors.New("listener setup failed")
	var mounted http.Handler
	err := app.OnServe().Trigger(event, func(event *core.ServeEvent) error {
		var err error
		mounted, err = event.Router.BuildMux()
		if err != nil {
			return err
		}
		if status := webManifestStatus(mounted); status != http.StatusOK {
			t.Fatalf("mount returned %d before startup failed", status)
		}
		return startupErr
	})
	if !errors.Is(err, startupErr) {
		t.Fatalf("startup error = %v, want %v", err, startupErr)
	}
	if status := webManifestStatus(mounted); status != http.StatusNotFound {
		t.Fatalf("Web root returned %d after failed startup, want 404", status)
	}
	if err := terminate(app); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayFailedStartupKeepsPocketBaseOpenOnMissedLiveJoin(t *testing.T) {
	t.Setenv(mediaBufferEnabledEnv, "false")
	t.Setenv("GATEWAY_AUDIO_TRANSCODING_ENABLED", "false")
	t.Setenv("GATEWAY_WEB_SUBTITLES_ENABLED", "false")
	t.Setenv("GATEWAY_WEB_ASSETS_DIR", "")
	app := newProductionGatewayApp(t)
	original := newAdminAPIForMount
	t.Cleanup(func() { newAdminAPIForMount = original })
	synctest.Test(t, func(t *testing.T) {
		t.Cleanup(func() { _ = app.ClearBootstrap() })
		building, release := make(chan struct{}), make(chan struct{})
		defer close(release)
		newAdminAPIForMount = func(cfg adminapi.Config) (*adminapi.Server, error) {
			cfg.Telemetry.SetTranscodingProvider(func() transcode.Observation {
				close(building)
				<-release
				return transcode.Observation{}
			})
			return original(cfg)
		}
		startupErr := errors.New("listener setup failed")
		err := app.OnServe().Trigger(newLifecycleServeEvent(t, app), func(event *core.ServeEvent) error {
			handler, err := event.Router.BuildMux()
			if err != nil {
				return err
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/admin/api/v1/live", nil)
			req.AddCookie(lifecycleAdminCookie(t, app, handler))
			done := make(chan struct{})
			go func() {
				defer close(done)
				handler.ServeHTTP(httptest.NewRecorder(), req)
			}()
			select {
			case <-building:
				return startupErr
			case <-done:
				return errors.New("live request exited before building a frame")
			}
		})
		if !errors.Is(err, startupErr) || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("startup returned %v, want startup error and live join deadline", err)
		}
		if err := terminate(app); !errors.Is(err, errShutdownIncomplete) || !app.IsBootstrapped() {
			t.Errorf("termination returned %v, PocketBase bootstrapped = %t", err, app.IsBootstrapped())
		}
	})
}

func newLifecycleServeEvent(t *testing.T, app core.App) *core.ServeEvent {
	t.Helper()
	routes, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	return &core.ServeEvent{App: app, Router: routes, Server: &http.Server{}}
}

func webManifestStatus(handler http.Handler) int {
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/emby/web/manifest.json", nil))
	return response.Code
}

func lifecycleAdminCookie(t *testing.T, app core.App, handler http.Handler) *http.Cookie {
	t.Helper()
	collection, err := app.FindCachedCollectionByNameOrId(core.CollectionNameSuperusers)
	if err != nil {
		t.Fatal(err)
	}
	superuser := core.NewRecord(collection)
	superuser.SetEmail("shutdown@example.test")
	superuser.SetPassword("OfflineTest1!")
	if err := app.Save(superuser); err != nil {
		t.Fatal(err)
	}
	token, err := superuser.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"token": token})
	req := httptest.NewRequest(http.MethodPost, "http://admin.example.test/admin/api/v1/session", bytes.NewReader(body))
	req.Header.Set("Origin", "http://admin.example.test")
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == adminauth.CookieDev || cookie.Name == adminauth.CookieSecure {
			return cookie
		}
	}
	t.Fatalf("session cookie missing: %d %s", response.Code, response.Body.String())
	return nil
}

type shutdownSSEWriter struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
}

func (w *shutdownSSEWriter) Flush() {
	w.ResponseRecorder.Flush()
	select {
	case w.flushed <- struct{}{}:
	default:
	}
}
