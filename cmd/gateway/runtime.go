package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminapi"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminmedia"
	"github.com/xxxbrian/emby-auth-gateway/internal/embyweb"
	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
	"github.com/xxxbrian/emby-auth-gateway/internal/history"
	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbstore"
	"github.com/xxxbrian/emby-auth-gateway/internal/subtitles"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
)

const (
	gatewaySessionCleanup = "gatewaySessionCleanup"
	gatewayAuditCleanup   = "gatewayAuditLogCleanup"
	workerShutdownLimit   = 6 * time.Second
	historyShutdownLimit  = 11 * time.Second
)

var errShutdownIncomplete = errors.New("gateway shutdown incomplete")

// gatewayRuntime owns the mounted server. mu gates admissions during shutdown.
type gatewayRuntime struct {
	app     core.App
	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	startup chan struct{}
	work    sync.WaitGroup

	startupErr error

	terminateOnce sync.Once
	terminateErr  error
	closeOnce     sync.Once
	closeErr      error

	server        *http.Server
	gateway       *gateway.Server
	web           *embyweb.Server
	store         *pbstore.Store
	adminAPI      *adminapi.Server
	adminMedia    *adminmedia.Service
	audio         *transcode.Manager
	captions      *subtitles.Manager
	emitter       *observe.Emitter
	registry      *telemetry.Registry
	telemetryStop context.CancelFunc
	telemetryDone chan struct{}
	historyStop   context.CancelFunc
	historyDone   chan struct{}
}

// bindGatewayRuntime brackets PocketBase v0.40's HTTP shutdown hook (-9999).
// The first trigger owns the chain through bootstrap cleanup or restart.
func bindGatewayRuntime(app core.App) *gatewayRuntime {
	ctx, cancel := context.WithCancel(context.Background())
	r := &gatewayRuntime{app: app, ctx: ctx, cancel: cancel}
	app.OnTerminate().Bind(&hook.Handler[*core.TerminateEvent]{Priority: -10000, Func: r.terminate})
	app.OnTerminate().Bind(&hook.Handler[*core.TerminateEvent]{Priority: -9998, Func: func(event *core.TerminateEvent) error {
		err := r.close()
		if errors.Is(err, errShutdownIncomplete) {
			select {
			case <-r.startup:
				return errors.Join(r.startupErr, err)
			default:
				return err
			}
		}
		return errors.Join(err, event.Next())
	}})
	r.bindServe()
	return r
}

func (r *gatewayRuntime) terminate(event *core.TerminateEvent) error {
	r.terminateOnce.Do(func() {
		r.stopAdmission()
		r.terminateErr = event.Next()
	})
	return r.terminateErr
}

func (r *gatewayRuntime) beginStartup() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if r.startup != nil {
		return errors.New("gateway startup already attempted")
	}
	r.startup = make(chan struct{})
	return nil
}

func (r *gatewayRuntime) enter() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		return false
	}
	r.work.Add(1)
	return true
}

func (r *gatewayRuntime) stopAdmission() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancel()
	return r.startup
}

func (r *gatewayRuntime) wrapHTTP() {
	if r.server == nil {
		return
	}
	wrapServerHandler(r.server)
	next := r.server.Handler
	r.server.BaseContext = func(net.Listener) context.Context { return r.ctx }
	r.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if !r.enter() {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		defer r.work.Done()
		next.ServeHTTP(w, request)
	})
}

func (r *gatewayRuntime) acquireReconfigure(ctx context.Context, force bool) (func(bool), error) {
	if !force {
		if r.captions != nil && r.captions.HasActiveWork() {
			return nil, gateway.ErrActiveMedia
		}
		if r.audio != nil && r.audio.HasActiveWork() {
			return nil, gateway.ErrActiveMedia
		}
	}
	return r.gateway.TryAcquireReconfigure(ctx, force)
}

func (r *gatewayRuntime) registerMaintenance(retentionDays int) error {
	if err := r.app.Cron().Add(gatewaySessionCleanup, "@hourly", func() {
		if !r.enter() {
			return
		}
		defer r.work.Done()
		if err := r.store.PruneGatewaySessions(r.ctx, time.Now().UTC()); err != nil && r.ctx.Err() == nil {
			r.app.Logger().Warn("Failed to cleanup gateway sessions", "error", err)
		}
		r.refreshUpstream()
	}); err != nil {
		return err
	}
	return r.app.Cron().Add(gatewayAuditCleanup, "@daily", func() {
		if !r.enter() {
			return
		}
		defer r.work.Done()
		if err := r.store.PruneAuditLogs(r.ctx, time.Now().UTC(), retentionDays); err != nil && r.ctx.Err() == nil {
			r.app.Logger().Warn("Failed to cleanup audit logs", "error", err)
		}
	})
}

func (r *gatewayRuntime) startGatewayBackground() {
	if !r.enter() {
		return
	}
	go func() {
		defer r.work.Done()
		// RefreshUpstreamServerInfo validates the anonymous image namespace after
		// its own public probe, so a separate validate here would make startup
		// probe /System/Info/Public twice back to back.
		r.refreshUpstream()
	}()
}

func (r *gatewayRuntime) refreshUpstream() {
	if err := r.gateway.RefreshUpstreamServerInfo(r.ctx); err != nil && r.ctx.Err() == nil {
		r.app.Logger().Warn("Failed to refresh backend server info", "error", err)
	}
}

func (r *gatewayRuntime) startObservability(recorder *history.Recorder) {
	telemetryCtx, telemetryStop := context.WithCancel(context.Background())
	r.telemetryStop, r.telemetryDone = telemetryStop, make(chan struct{})
	go func() {
		defer close(r.telemetryDone)
		r.registry.Start(telemetryCtx)
	}()
	historyCtx, historyStop := context.WithCancel(context.Background())
	r.historyStop, r.historyDone = historyStop, make(chan struct{})
	go func() {
		defer close(r.historyDone)
		recorder.Run(historyCtx)
	}()
}

func (r *gatewayRuntime) close() error {
	startup := r.stopAdmission()
	if startup == nil {
		return nil
	}
	if err := awaitShutdown(startup, workerShutdownLimit); err != nil {
		return fmt.Errorf("wait for gateway startup: %w", err)
	}
	r.closeOnce.Do(func() {
		r.app.Cron().Remove(gatewaySessionCleanup)
		r.app.Cron().Remove(gatewayAuditCleanup)
		if r.server != nil {
			r.closeErr = r.server.Close()
		}
		r.closeErr = errors.Join(r.closeErr, r.stopWorkers())
		if errors.Is(r.closeErr, errShutdownIncomplete) {
			return
		}
		if r.store != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			err := r.store.CloseAudits(ctx)
			cancel()
			if err != nil {
				r.closeErr = errors.Join(r.closeErr, fmt.Errorf("drain gateway audits: %w: %w", errShutdownIncomplete, err))
				return
			}
		}
		r.emitter.Close()
		if r.telemetryStop != nil {
			err := awaitShutdown(r.telemetryDone, 2*time.Second)
			r.telemetryStop()
			if err != nil {
				r.closeErr = errors.Join(r.closeErr, fmt.Errorf("drain telemetry: %w", err))
				return
			}
		}
		if r.historyStop != nil {
			r.historyStop()
			if err := awaitShutdown(r.historyDone, historyShutdownLimit); err != nil {
				r.closeErr = errors.Join(r.closeErr, fmt.Errorf("finish history: %w", err))
			}
		}
	})
	return r.closeErr
}

func (r *gatewayRuntime) stopWorkers() error {
	closers := []func() error{func() error {
		r.work.Wait()
		return r.web.Close()
	}}
	if r.gateway != nil {
		closers = append(closers, r.gateway.Close)
	}
	if r.adminAPI != nil {
		closers = append(closers, func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := r.adminAPI.CloseLive(ctx); err != nil {
				return fmt.Errorf("%w: %w", errShutdownIncomplete, err)
			}
			return nil
		})
	}
	if r.adminMedia != nil {
		closers = append(closers, func() error { r.adminMedia.Close(); return nil })
	}
	if r.audio != nil {
		closers = append(closers, r.audio.Close)
	}
	if r.captions != nil {
		closers = append(closers, r.captions.Close)
	}
	results := make(chan error, len(closers))
	for _, closeWorker := range closers {
		go func() { results <- closeWorker() }()
	}
	deadline := time.After(workerShutdownLimit)
	var err error
	for range closers {
		select {
		case closeErr := <-results:
			err = errors.Join(err, closeErr)
		case <-deadline:
			return errors.Join(err, fmt.Errorf("stop gateway workers: %w: %w", errShutdownIncomplete, context.DeadlineExceeded))
		}
	}
	return err
}

func awaitShutdown(done <-chan struct{}, limit time.Duration) error {
	select {
	case <-done:
		return nil
	case <-time.After(limit):
		return fmt.Errorf("%w: %w", errShutdownIncomplete, context.DeadlineExceeded)
	}
}
