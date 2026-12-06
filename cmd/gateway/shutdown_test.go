package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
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
		defer runtime.work.Done()
		started := time.Now()
		err := terminate(app)
		if elapsed := time.Since(started); !errors.Is(err, context.DeadlineExceeded) || elapsed != workerShutdownLimit {
			t.Errorf("termination returned %v after %s, want deadline after %s", err, elapsed, workerShutdownLimit)
		}
		if !app.IsBootstrapped() || !runtime.emitter.TryEmit(observe.Event{}) {
			t.Fatal("PocketBase or the emitter closed before the producer joined")
		}
		var value int
		if err := app.DB().NewQuery("SELECT 1").Row(&value); err != nil {
			t.Errorf("producer could not use PocketBase after the missed join: %v", err)
		}
	})
}

func TestGatewayShutdownPersistsImmediateRequest(t *testing.T) {
	app := newShutdownCLI(t, "")
	defer app.ClearBootstrap()
	ready := make(chan context.Context, 1)
	var server *http.Server
	app.OnServe().Bind(&hook.Handler[*core.ServeEvent]{Priority: -1, Func: func(event *core.ServeEvent) error {
		event.InstallerFunc = nil
		if err := event.Next(); err != nil {
			return err
		}
		server = event.Server
		baseContext := server.BaseContext
		server.BaseContext = func(listener net.Listener) context.Context {
			ctx := baseContext(listener)
			ready <- ctx
			return ctx
		}
		return nil
	}})
	handoff := make(chan struct{})
	app.OnTerminate().Bind(&hook.Handler[*core.TerminateEvent]{Priority: -10001, Func: func(event *core.TerminateEvent) error {
		if !event.IsRestart {
			close(handoff)
		}
		return event.Next()
	}})
	command := startShutdownCLI(app)
	var ctx context.Context
	select {
	case ctx = <-ready:
	case err := <-command:
		t.Fatalf("serve exited before listening: %v", err)
	}
	request := httptest.NewRequest(http.MethodGet, "/emby/Items", nil)
	server.Handler.ServeHTTP(httptest.NewRecorder(), request)
	writer := &shutdownSSEWriter{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	done := startShutdownSSE(t, ctx, app, server.Handler, writer)
	select {
	case <-writer.flushed:
	case <-done:
		t.Fatalf("live exited before first frame: %d %s", writer.Code, writer.Body.String())
	}

	restart := make(chan error, 1)
	go func() {
		restart <- app.OnTerminate().Trigger(&core.TerminateEvent{App: app, IsRestart: true}, func(event *core.TerminateEvent) error {
			select {
			case err := <-command:
				return fmt.Errorf("serve returned while restart still owned finalization: %v", err)
			case <-time.After(250 * time.Millisecond):
				return event.App.ClearBootstrap()
			}
		})
	}()
	<-handoff
	close(writer.release)
	if err := <-restart; err != nil {
		t.Fatal(err)
	}
	if err := <-command; err != nil {
		t.Fatal(err)
	}
	<-done
	response := httptest.NewRecorder()
	server.Handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("request after shutdown = %d, want 503", response.Code)
	}
	reopened := newGatewayApp()
	if err := reopened.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	defer reopened.ClearBootstrap()
	var requests int
	if err := reopened.DB().NewQuery("SELECT coalesce(sum(requests), 0) FROM metric_rollups WHERE resolution = '1m'").Row(&requests); err != nil || requests != 1 {
		t.Fatalf("requests after shutdown and reopen = %d, %v, want 1", requests, err)
	}
}

func TestGatewayFailedStartup(t *testing.T) {
	t.Run("closes Web root", func(t *testing.T) { testFailedStartup(t, false) })
	t.Run("keeps PocketBase open on missed live join", func(t *testing.T) { testFailedStartup(t, true) })
}

func testFailedStartup(t *testing.T, stallLive bool) {
	t.Helper()
	app := newShutdownCLI(t, writeReadyWebAssets(t))
	original := newAdminAPIForMount
	t.Cleanup(func() { newAdminAPIForMount = original })
	t.Cleanup(func() { _ = app.ClearBootstrap() })
	building, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	if stallLive {
		newAdminAPIForMount = func(cfg adminapi.Config) (*adminapi.Server, error) {
			cfg.Telemetry.SetTranscodingProvider(func() transcode.Observation {
				close(building)
				<-release
				return transcode.Observation{}
			})
			return original(cfg)
		}
	}
	startupErr := errors.New("listener setup failed")
	mounted, fail := make(chan http.Handler, 1), make(chan struct{})
	app.OnServe().BindFunc(func(event *core.ServeEvent) error {
		handler, err := event.Router.BuildMux()
		if err != nil {
			return err
		}
		mounted <- handler
		<-fail
		return startupErr
	})
	command := startShutdownCLI(app)
	var handler http.Handler
	select {
	case handler = <-mounted:
	case err := <-command:
		t.Fatalf("serve exited before mounting routes: %v", err)
	}
	if status := webManifestStatus(handler); status != http.StatusOK {
		t.Errorf("mount returned %d before startup failed", status)
	}
	if stallLive {
		select {
		case <-building:
		case <-startShutdownSSE(t, t.Context(), app, handler, httptest.NewRecorder()):
			t.Error("live request exited before building a frame")
		}
	}
	close(fail)
	err := <-command
	if !errors.Is(err, startupErr) || errors.Is(err, errShutdownIncomplete) != stallLive ||
		errors.Is(err, context.DeadlineExceeded) != stallLive || app.IsBootstrapped() != stallLive {
		t.Errorf("serve returned %v, PocketBase bootstrapped = %t (stalled live producer = %t)", err, app.IsBootstrapped(), stallLive)
	}
	if !stallLive {
		if status := webManifestStatus(handler); status != http.StatusNotFound {
			t.Fatalf("Web root returned %d after failed startup, want 404", status)
		}
	}
}

func newShutdownCLI(t *testing.T, assets string) *pocketbase.PocketBase {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv(mediaBufferEnabledEnv, "false")
	t.Setenv("GATEWAY_AUDIO_TRANSCODING_ENABLED", "false")
	t.Setenv("GATEWAY_WEB_SUBTITLES_ENABLED", "false")
	t.Setenv("GATEWAY_WEB_ASSETS_DIR", assets)
	app := newCLIApp()
	app.RootCmd.SetArgs([]string{"serve", "--http=127.0.0.1:0"})
	return app
}

func startShutdownCLI(app *pocketbase.PocketBase) <-chan error {
	done := make(chan error, 1)
	go func() { done <- executeCommand(app, commandServe) }()
	return done
}

func startShutdownSSE(t *testing.T, ctx context.Context, app core.App, handler http.Handler, writer http.ResponseWriter) <-chan struct{} {
	t.Helper()
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/admin/api/v1/live", nil)
	request.AddCookie(lifecycleAdminCookie(t, app, handler))
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(writer, request)
	}()
	return done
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
	release chan struct{}
}

func (w *shutdownSSEWriter) Flush() {
	w.ResponseRecorder.Flush()
	close(w.flushed)
	<-w.release
}
