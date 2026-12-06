package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/adminapi"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminauth"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminmedia"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminquery"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminui"
	"github.com/xxxbrian/emby-auth-gateway/internal/history"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
	"github.com/pocketbase/pocketbase/tools/router"
)

// adminConfig is loaded from environment for the public admin control plane.
// Admin is always mounted. CSRF uses same-origin checks (request Origin vs Host),
// so no fixed GATEWAY_ADMIN_ORIGIN is required at startup.
type adminConfig struct {
	Media              *adminmedia.Service
	MatchMediaIdentity func(stored, itemType, name, seriesID string) bool
	AuditRetentionDays int
	MediaBufferEnabled func() bool
	HistoryRetention   history.Retention
	History            adminapi.HistoryReader
	HistoryStatus      func() history.Status
}

var newAdminAPIForMount = adminapi.New

func adminConfigFromEnv() adminConfig {
	days := 30
	if v := strings.TrimSpace(os.Getenv("GATEWAY_ADMIN_AUDIT_RETENTION_DAYS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			days = n
		}
	}
	return adminConfig{
		AuditRetentionDays: days,
		HistoryRetention:   historyRetentionFromEnv(os.LookupEnv),
	}
}

// historyRetentionFromEnv reads GATEWAY_ADMIN_HISTORY_{MINUTE,HOUR,PLAYBACK,STREAM}_DAYS.
// 0 keeps rows forever; invalid or negative values keep the default.
func historyRetentionFromEnv(lookup func(string) (string, bool)) history.Retention {
	ret := history.DefaultRetention()
	for name, dst := range map[string]*time.Duration{
		"GATEWAY_ADMIN_HISTORY_MINUTE_DAYS":   &ret.Minute,
		"GATEWAY_ADMIN_HISTORY_HOUR_DAYS":     &ret.Hour,
		"GATEWAY_ADMIN_HISTORY_PLAYBACK_DAYS": &ret.Playback,
		"GATEWAY_ADMIN_HISTORY_STREAM_DAYS":   &ret.Stream,
	} {
		v, ok := lookup(name)
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 && n <= 36500 {
			*dst = time.Duration(n) * 24 * time.Hour
		}
	}
	return ret
}

// mountAdmin always mounts the admin API and SPA.
// Always reserves /admin/service/registration/{path} so the SPA cannot capture it:
// registration handler when webReady, deliberate 404 otherwise.
// acquireReconfigure is the reconfigure exclusion gate and is required.
// Does not require GATEWAY_ADMIN_ORIGIN or GATEWAY_PUBLIC_URL.
func mountAdmin(
	r *router.Router[*core.RequestEvent],
	app core.App,
	cfg adminConfig,
	registry *telemetry.Registry,
	acquireReconfigure func(ctx context.Context, force bool) (release func(swapped bool), err error),
	webReady bool,
	startedAt time.Time,
	bootID string,
) error {
	if r == nil {
		return nil
	}

	// Always reserve registration path (handler or deliberate 404).
	// When web is ready, mountGatewayRoutes already mounts the real handler;
	// when not, mount an explicit 404 so SPA fallback cannot capture it.
	if !webReady {
		r.Any(fixedRegistrationWild, func(e *core.RequestEvent) error {
			http.NotFound(e.Response, e.Request)
			return nil
		})
	}

	// SPA posts to PB superuser auth directly; rate-limit before session exchange.
	// Match both collection name and resolved id (clients may use either).
	bindSuperuserAuthRateLimit(r, adminauth.NewRateLimiter(superuserAuthRateLimit, superuserAuthRateWindow), superuserAuthCollectionIDs(app)...)

	api, err := newAdminAPIForMount(adminapi.Config{
		App:                app,
		Media:              cfg.Media,
		MatchMediaIdentity: cfg.MatchMediaIdentity,
		Sessions:           adminauth.NewStore(adminauth.DefaultMaxSessions),
		Query:              adminquery.New(app, adminquery.DefaultConcurrency),
		Telemetry:          registry,
		MediaBufferEnabled: cfg.MediaBufferEnabled,
		AcquireReconfigure: acquireReconfigure,
		StartedAt:          startedAt,
		BootID:             bootID,
		History:            cfg.History,
		HistoryStatus:      cfg.HistoryStatus,
	})
	if err != nil {
		return err
	}
	api.Mount(r)
	app.OnTerminate().Bind(&hook.Handler[*core.TerminateEvent]{Priority: -9999, Func: func(event *core.TerminateEvent) error {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return errors.Join(api.CloseLive(ctx), event.Next())
	}})

	// SPA under /admin (exact + wildcard). Use Any (not GET-only) so the pattern
	// does not conflict with methodless registration routes under
	// /admin/service/registration/{path}. More-specific /admin/api/v1/* and
	// registration routes still win by path specificity.
	dist, err := fs.Sub(adminui.Dist, "dist")
	if err != nil {
		return fmt.Errorf("adminui dist: %w", err)
	}
	spa := apis.Static(dist, true)
	// Security headers for SPA HTML/assets.
	spaAction := func(e *core.RequestEvent) error {
		// Defense in depth: never serve SPA for reserved subtrees if routing ever mis-matches.
		p := e.Request.URL.Path
		if strings.HasPrefix(p, "/admin/api/") || strings.HasPrefix(p, "/admin/service/") {
			http.NotFound(e.Response, e.Request)
			return nil
		}
		h := e.Response.Header()
		h.Set("Cache-Control", "private, no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		// Never CORS * on admin SPA.
		h.Del("Access-Control-Allow-Origin")
		return spa(e)
	}
	r.Any("/admin", spaAction).Unbind(apis.DefaultCorsMiddlewareId)
	r.Any("/admin/{path...}", spaAction).Unbind(apis.DefaultCorsMiddlewareId)

	return nil
}

func cleanupAuditLogs(ctx context.Context, app core.App, now time.Time, retentionDays int) error {
	if retentionDays <= 0 {
		retentionDays = 30
	}
	cutoff := cleanupDateCeiling(now.Add(-time.Duration(retentionDays) * 24 * time.Hour))
	_, err := app.DB().NewQuery("delete from audit_logs where created < {:cutoff}").
		WithContext(ctx).Bind(map[string]any{"cutoff": cutoff}).Execute()
	return err
}
