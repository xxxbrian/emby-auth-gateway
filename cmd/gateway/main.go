package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/adminmedia"
	"github.com/xxxbrian/emby-auth-gateway/internal/controlplane"
	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
	"github.com/xxxbrian/emby-auth-gateway/internal/history"
	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbschema"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbsetup"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbstore"
	"github.com/xxxbrian/emby-auth-gateway/internal/subtitles"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
	"github.com/xxxbrian/emby-auth-gateway/internal/version"
	"github.com/xxxbrian/emby-auth-gateway/internal/webcontext"

	"github.com/pocketbase/pocketbase"
	pbcmd "github.com/pocketbase/pocketbase/cmd"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func main() {
	if code := runGateway(os.Args[1:]); code != 0 {
		os.Exit(code)
	}
}

func runGateway(args []string) int {
	validation := newCLIAppForRun()
	mode, err := validateCommand(validation, args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	app := newCLIAppForRun()
	app.RootCmd.SetArgs(args)
	if err := executeCommand(app, mode); err != nil {
		// PocketBase silences cobra's own error output and returns command
		// errors instead, so this is the only place they are printed.
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// executeCommand runs the resolved command. serve and superuser need the
// database: they bootstrap explicitly (so PocketBase's own os.Args based
// bootstrap skip never applies) and then go through app.Execute, which
// returns the command error, handles SIGINT/SIGTERM and triggers OnTerminate
// followed by ClearBootstrap. Direct commands (setup, version, help) must not
// bootstrap up front, so they run the command tree and terminate here.
func executeCommand(app *pocketbase.PocketBase, mode commandMode) error {
	if mode == commandDirect {
		return errors.Join(app.RootCmd.Execute(), terminate(app))
	}
	if err := app.Bootstrap(); err != nil {
		return errors.Join(err, terminate(app))
	}
	return app.Execute()
}

type commandMode uint8

const (
	commandDirect commandMode = iota
	commandServe
	commandSuperuser
)

var newCLIAppForRun = newCLIApp

var (
	mediaBufferStartupDepsForServe = productionMediaBufferStartupDeps
	startTelemetryForServe         = func(registry *telemetry.Registry) { go registry.Start(context.Background()) }
	// History recording is best-effort and stops with the app.
	startHistoryForServe = func(app core.App, recorder *history.Recorder) {
		ctx, cancel := context.WithCancel(context.Background())
		app.OnTerminate().BindFunc(func(e *core.TerminateEvent) error {
			cancel()
			return e.Next()
		})
		go recorder.Run(ctx)
	}
	newGatewayServerForServe       = gateway.NewServer
	mountGatewayRoutesForServe     = mountGatewayRoutes
	mountAdminForServe             = mountAdmin
	startGatewayBackgroundForServe = startGatewayBackground
)

func newCLIApp() *pocketbase.PocketBase {
	app := newGatewayApp()
	registerSystemCommands(app)
	app.RootCmd.FParseErrWhitelist.UnknownFlags = false
	return app
}

func registerSystemCommands(app *pocketbase.PocketBase) {
	for _, command := range app.RootCmd.Commands() {
		if command.Name() == "serve" || command.Name() == "superuser" {
			panic("PocketBase system command registered twice")
		}
	}
	app.RootCmd.AddCommand(pbcmd.NewServeCommand(app, true), pbcmd.NewSuperuserCommand(app))
}

// validateCommand resolves syntax against a disposable command tree. It never
// executes a command or bootstraps an application.
func validateCommand(app *pocketbase.PocketBase, args []string) (commandMode, error) {
	root := app.RootCmd
	root.InitDefaultHelpFlag()
	root.InitDefaultVersionFlag()
	command, remaining, err := root.Find(args)
	if err != nil {
		return commandDirect, err
	}
	if err := command.ParseFlags(remaining); err != nil {
		if errors.Is(err, pflag.ErrHelp) {
			return commandDirect, nil
		}
		return commandDirect, err
	}
	if commandFlagRequested(root, "help") || commandFlagRequested(root, "version") || commandFlagRequested(command, "help") {
		return commandDirect, nil
	}
	if err := command.ValidateRequiredFlags(); err != nil {
		return commandDirect, err
	}
	positionals := command.Flags().Args()
	if command.Args != nil {
		if err := command.ValidateArgs(positionals); err != nil {
			return commandDirect, err
		}
	}
	if command.HasSubCommands() && command.Run == nil && command.RunE == nil {
		if len(positionals) > 0 || command.Name() == "superuser" {
			return commandDirect, fmt.Errorf("unknown or incomplete command %q", command.CommandPath())
		}
	}
	if command == root {
		return commandDirect, nil
	}
	for command.HasParent() && command.Parent() != root {
		command = command.Parent()
	}
	switch command.Name() {
	case "serve":
		return commandServe, nil
	case "superuser":
		return commandSuperuser, nil
	default:
		return commandDirect, nil
	}
}

func commandFlagRequested(command *cobra.Command, name string) bool {
	flag := command.Flags().Lookup(name)
	return flag != nil && flag.Changed
}

// terminate triggers OnTerminate and always releases the bootstrap state,
// even when a terminate hook fails without calling Next.
func terminate(app *pocketbase.PocketBase) error {
	event := &core.TerminateEvent{App: app}
	terminateErr := app.OnTerminate().Trigger(event, func(*core.TerminateEvent) error { return nil })
	return errors.Join(terminateErr, app.ClearBootstrap())
}

func newGatewayApp() *pocketbase.PocketBase {
	app := pocketbase.New()
	app.RootCmd.Version = version.Version
	app.RootCmd.AddCommand(pbsetup.NewCommand(app))
	versionCommand := newVersionCommand()
	versionCommand.Args = cobra.NoArgs
	versionCommand.FParseErrWhitelist.UnknownFlags = false
	app.RootCmd.AddCommand(versionCommand)
	registerActivityLogTokenRedaction(app)
	controlplane.BindGatewayUserSessionRevocation(app)

	app.OnBootstrap().BindFunc(func(e *core.BootstrapEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		return pbschema.Ensure(e.App)
	})

	app.OnServe().BindFunc(func(e *core.ServeEvent) error {
		var mediaBuffer *gateway.MediaBuffer
		if err := injectMediaBufferStartup(mediaBufferStartupDepsForServe(), func(controller *gateway.MediaBuffer) {
			mediaBuffer = controller
		}); err != nil {
			return err
		}

		startedAt := time.Now().UTC()
		emitter := observe.NewEmitter(1024)
		registry := telemetry.New(emitter)
		audioCfg, audioEnabled, err := audioTranscodeConfig(os.LookupEnv, registry.BootID())
		if err != nil {
			return err
		}
		var audio *transcode.Manager
		if audioEnabled {
			audio, err = transcode.New(context.Background(), audioCfg)
			if err != nil {
				return err
			}
			bindTranscodeSessionRetirement(e.App, audio)
			registry.SetTranscodingProvider(audio.Snapshot)
			e.App.OnTerminate().BindFunc(func(event *core.TerminateEvent) error { return errors.Join(audio.Close(), event.Next()) })
		}
		mounted := false
		var captions *subtitles.Manager
		defer func() {
			if audio != nil && !mounted {
				_ = audio.Close()
			}
			if captions != nil && !mounted {
				_ = captions.Close()
			}
		}()
		web, err := newEmbyWebServer(webAssetsDirFromEnv(), os.Getenv("GATEWAY_PUBLIC_URL"))
		if err != nil {
			return err
		}
		webReady := webReadyForRootRedirect(web)
		trustedProxy := trustedProxyFromSettings(e.App)
		captionCfg, captionEnabled, captionErr := subtitleConfig(os.LookupEnv, registry.BootID())
		var webMarker *webcontext.Manager
		captionReason := ""
		if captionEnabled && webReady {
			webMarker, err = webcontext.New(func() bool { return len(trustedProxy().Headers) > 0 })
			if err != nil {
				captionReason = "context_unavailable"
			}
		}
		if captionErr != nil {
			captionReason = "invalid_configuration"
		} else if captionEnabled && !webReady {
			captionReason = "web_unavailable"
		} else if captionEnabled && webMarker != nil {
			captions, err = subtitles.New(captionCfg)
			if err != nil {
				captionReason = "cache_unavailable"
			} else {
				e.App.OnTerminate().BindFunc(func(event *core.TerminateEvent) error { return errors.Join(captions.Close(), event.Next()) })
				registry.SetSubtitlesProvider(captions.Snapshot)
			}
		}
		if captionReason != "" {
			e.App.Logger().Warn("Web subtitle recovery unavailable; existing playback services continue", "reason", captionReason)
			registry.SetSubtitlesProvider(func() subtitles.Snapshot {
				return subtitles.Snapshot{BootID: registry.BootID(), Reason: captionReason, Jobs: []subtitles.JobView{}}
			})
		}

		store := pbstore.New(e.App)
		closeAudits := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			store.CloseAudits(ctx)
		}
		e.App.OnTerminate().BindFunc(func(event *core.TerminateEvent) error {
			closeAudits()
			return event.Next()
		})
		defer func() {
			if !mounted {
				closeAudits()
			}
		}()

		gw := newGatewayServerForServe(gateway.Config{
			PublicBaseURL:            strings.TrimRight(os.Getenv("GATEWAY_PUBLIC_URL"), "/"),
			GatewayBasePath:          fixedGatewayBasePath,
			GatewayServerID:          envDefault("GATEWAY_SERVER_ID", "emby-auth-gateway"),
			MinResumePct:             envFloatDefault("GATEWAY_MIN_RESUME_PCT", 0),
			MaxResumePct:             envFloatDefault("GATEWAY_MAX_RESUME_PCT", 0),
			MinResumeDurationSeconds: envFloatDefault("GATEWAY_MIN_RESUME_DURATION_SECONDS", 0),
			Emitter:                  emitter,
			Meter:                    registry.Meter(),
			MediaBuffer:              mediaBuffer,
			MediaBufferLive:          registry.MediaBufferLive(),
			Transcoder:               audio,
			Subtitles:                captions,
			WebContext:               webMarker,
			WebSubtitlesEnabled:      captionEnabled,
			TrustedProxy:             trustedProxy,
		}, store)
		registry.SetMediaBufferProvider(gw.MediaBufferControllerSnapshot)
		// Telemetry consumer is best-effort; never block gateway start.
		startTelemetryForServe(registry)
		var webHandler http.Handler = web
		if webMarker != nil {
			webHandler = webMarker.Wrap(web)
		}
		mountGatewayRoutesForServe(e.Router, webHandler, gw, webReady)

		adminCfg := adminConfigFromEnv()
		recorder := history.NewRecorder(e.App, registry, adminCfg.HistoryRetention)
		adminCfg.History = history.NewReader(e.App, adminCfg.HistoryRetention)
		adminCfg.HistoryStatus = recorder.Status
		startHistoryForServe(e.App, recorder)
		adminCfg.Media = adminmedia.New(gw)
		adminCfg.MatchMediaIdentity = gateway.MediaFingerprintMatches
		adminCfg.MediaBufferEnabled = func() bool { return mediaBuffer != nil }
		// Non-forced swaps refuse active jobs and media copies. Forced swaps
		// interrupt admitted copies and wait for their cleanup.
		acquireReconfigure := func(ctx context.Context, force bool) (func(bool), error) {
			if !force && captions != nil && captions.HasActiveWork() {
				return nil, gateway.ErrActiveMedia
			}
			if !force && audio != nil && audio.HasActiveWork() {
				return nil, gateway.ErrActiveMedia
			}
			return gw.TryAcquireReconfigure(ctx, force)
		}
		if err := mountAdminForServe(e.Router, e.App, adminCfg, registry, acquireReconfigure, webReady, startedAt, registry.BootID()); err != nil {
			return err
		}

		startGatewayBackgroundForServe(e, gw)

		if err := e.App.Cron().Add("gatewaySessionCleanup", "@hourly", func() {
			if err := cleanupGatewaySessions(e.App, time.Now().UTC()); err != nil {
				e.App.Logger().Warn("Failed to cleanup gateway sessions", "error", err)
			}
			if err := gw.RefreshUpstreamServerInfo(context.Background()); err != nil {
				e.App.Logger().Warn("Failed to refresh backend server info", "error", err)
			}
		}); err != nil {
			return err
		}

		if err := e.App.Cron().Add("gatewayAuditLogCleanup", "@daily", func() {
			if err := cleanupAuditLogs(e.App, time.Now().UTC(), adminCfg.AuditRetentionDays); err != nil {
				e.App.Logger().Warn("Failed to cleanup audit logs", "error", err)
			}
		}); err != nil {
			return err
		}

		// Build the ServeMux (and set e.Server.Handler), then wrap with the
		// package-owned raw-path guard so traversal cannot clean into API routes.
		if err := e.Next(); err != nil {
			return err
		}
		wrapServerHandler(e.Server)
		mounted = true
		return nil
	})

	return app
}

func startGatewayBackground(e *core.ServeEvent, gw *gateway.Server) {
	go func() {
		if err := gw.ValidateAnonymousImageNamespace(context.Background()); err != nil {
			e.App.Logger().Warn("Anonymous image namespace unavailable", "error", err)
		}
		if err := gw.RefreshUpstreamServerInfo(context.Background()); err != nil {
			e.App.Logger().Warn("Failed to refresh backend server info", "error", err)
		}
	}()
}

// bindTranscodeSessionRetirement retires an owner's local audio conversion jobs
// as soon as their PocketBase session record is committed as revoked or deleted.
func bindTranscodeSessionRetirement(app core.App, audio *transcode.Manager) {
	if audio == nil {
		return
	}
	retire := func(record *core.Record) {
		if owner := record.GetString("gateway_token_hash"); owner != "" {
			audio.EndOwner(owner)
		}
	}
	app.OnRecordAfterUpdateSuccess("gateway_sessions").BindFunc(func(e *core.RecordEvent) error {
		if !e.Record.GetDateTime("revoked_at").IsZero() {
			retire(e.Record)
		}
		return e.Next()
	})
	app.OnRecordAfterDeleteSuccess("gateway_sessions").BindFunc(func(e *core.RecordEvent) error {
		retire(e.Record)
		return e.Next()
	})
}

func cleanupGatewaySessions(app core.App, now time.Time) error {
	cutoff := cleanupDateCeiling(now.Add(-7 * 24 * time.Hour))
	_, err := app.DB().NewQuery("delete from gateway_sessions where expires_at < {:cutoff} or (revoked_at is not null and revoked_at != '' and revoked_at < {:cutoff})").Bind(map[string]any{"cutoff": cutoff}).Execute()
	return err
}

func cleanupDateCeiling(at time.Time) string {
	return at.UTC().Add(time.Millisecond - time.Nanosecond).Format(types.DefaultDateLayout)
}

func envDefault(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func envFloatDefault(name string, fallback float64) float64 {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return fallback
	}
	return parsed
}
