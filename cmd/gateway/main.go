package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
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
	serviceEnvDepsForServe     = productionServiceEnvDeps
	newGatewayServerForServe   = gateway.NewServer
	mountGatewayRoutesForServe = mountGatewayRoutes
	mountAdminForServe         = mountAdmin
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

// terminate triggers OnTerminate and releases bootstrap state after runtime
// users have stopped, including when a hook returns an ordinary error.
func terminate(app *pocketbase.PocketBase) error {
	event := &core.TerminateEvent{App: app}
	terminateErr := app.OnTerminate().Trigger(event, func(*core.TerminateEvent) error { return nil })
	if errors.Is(terminateErr, errShutdownIncomplete) {
		return terminateErr
	}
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

	runtime := bindGatewayRuntime(app)
	app.OnServe().BindFunc(func(e *core.ServeEvent) (err error) {
		if err := runtime.beginStartup(); err != nil {
			return err
		}
		started := false
		defer func() {
			runtime.startupErr = err
			close(runtime.startup)
			if !started || runtime.ctx.Err() != nil {
				err = errors.Join(err, runtime.close())
			}
		}()
		runtime.server = e.Server

		// Every validated setting parses exactly once here; consumers receive
		// typed values and never read the environment again. Tolerated
		// invalid values are loud ahead of the fail-fast release, and values
		// that were always fatal still stop startup before any service runs.
		envDeps := serviceEnvDepsForServe()
		serviceCfg, configWarnings, configErr := parseServiceEnv(envDeps.LookupEnv)
		for _, warning := range configWarnings {
			e.App.Logger().Warn(warning)
		}
		if configErr != nil {
			return configErr
		}

		var mediaBuffer *gateway.MediaBuffer
		if err := injectMediaBufferStartup(serviceCfg.MediaBuffer, envDeps.Machine, func(controller *gateway.MediaBuffer) {
			mediaBuffer = controller
		}); err != nil {
			return err
		}

		startedAt := time.Now().UTC()
		runtime.emitter = observe.NewEmitter(1024)
		registry := telemetry.New(runtime.emitter)
		audioCfg, audioEnabled := serviceCfg.Audio.transcodeConfig(registry.BootID())
		var audio *transcode.Manager
		if audioEnabled {
			audio, err = transcode.New(runtime.ctx, audioCfg)
			if err != nil {
				// The manager strips configured paths from its diagnostics;
				// the composition root names the configuring key.
				switch {
				case errors.Is(err, transcode.ErrExecutableUnavailable):
					return fmt.Errorf("%s: %w", audioFFmpegPathEnv, err)
				case errors.Is(err, transcode.ErrCacheUnavailable):
					return fmt.Errorf("%s: %w", audioCacheDirEnv, err)
				}
				return err
			}
			runtime.audio = audio
			bindTranscodeSessionRetirement(e.App, audio)
			registry.SetTranscodingProvider(audio.Snapshot)
		}
		var captions *subtitles.Manager
		web, err := newEmbyWebServer(webAssetsDirFromEnv(), os.Getenv("GATEWAY_PUBLIC_URL"))
		if err != nil {
			return err
		}
		runtime.web = web
		webReady := webReadyForRootRedirect(web)
		trustedProxy := trustedProxyFromSettings(e.App)
		captionCfg, captionEnabled := serviceCfg.Subtitles.subtitleConfig(registry.BootID())
		captionInvalid := serviceCfg.Subtitles.Invalid
		var webMarker *webcontext.Manager
		captionReason := ""
		if captionEnabled && webReady {
			webMarker, err = webcontext.New(func() bool { return len(trustedProxy().Headers) > 0 })
			if err != nil {
				captionReason = "context_unavailable"
			}
		}
		if captionInvalid {
			captionReason = "invalid_configuration"
		} else if captionEnabled && !webReady {
			captionReason = "web_unavailable"
		} else if captionEnabled && webMarker != nil {
			captions, err = subtitles.New(captionCfg)
			if err != nil {
				captionReason = "cache_unavailable"
			} else {
				runtime.captions = captions
				registry.SetSubtitlesProvider(captions.Snapshot)
			}
		}
		if captionReason != "" {
			e.App.Logger().Warn("Web subtitle recovery unavailable; existing playback services continue", "reason", captionReason)
			registry.SetSubtitlesProvider(func() subtitles.Snapshot {
				return subtitles.Snapshot{BootID: registry.BootID(), Reason: captionReason, Jobs: []subtitles.JobView{}}
			})
		}

		if err := runtime.ctx.Err(); err != nil {
			return err
		}
		runtime.store = pbstore.New(e.App)

		gw := newGatewayServerForServe(gateway.Config{
			PublicBaseURL:            strings.TrimRight(os.Getenv("GATEWAY_PUBLIC_URL"), "/"),
			GatewayBasePath:          fixedGatewayBasePath,
			GatewayServerID:          envDefault("GATEWAY_SERVER_ID", "emby-auth-gateway"),
			MinResumePct:             serviceCfg.MinResumePct,
			MaxResumePct:             serviceCfg.MaxResumePct,
			MinResumeDurationSeconds: serviceCfg.MinResumeDurationSeconds,
			Emitter:                  runtime.emitter,
			Meter:                    registry.Meter(),
			MediaBuffer:              mediaBuffer,
			MediaBufferLive:          registry.MediaBufferLive(),
			Transcoder:               audio,
			Subtitles:                captions,
			WebContext:               webMarker,
			WebSubtitlesEnabled:      captionEnabled,
			TrustedProxy:             trustedProxy,
		}, runtime.store)
		runtime.gateway = gw
		registry.SetMediaBufferProvider(gw.MediaBufferControllerSnapshot)
		var webHandler http.Handler = web
		if webMarker != nil {
			webHandler = webMarker.Wrap(web)
		}
		mountGatewayRoutesForServe(e.Router, webHandler, gw, webReady)

		adminCfg := adminConfig{
			AuditRetentionDays: serviceCfg.AuditRetentionDays,
			HistoryRetention:   serviceCfg.HistoryRetention,
		}
		recorder := history.NewRecorder(e.App, registry, adminCfg.HistoryRetention)
		adminCfg.History = history.NewReader(e.App, adminCfg.HistoryRetention)
		adminCfg.HistoryStatus = recorder.Status
		runtime.adminMedia = adminmedia.New(gw)
		adminCfg.Media = runtime.adminMedia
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
		runtime.adminAPI, err = mountAdminForServe(e.Router, e.App, adminCfg, registry, acquireReconfigure, webReady, startedAt, registry.BootID())
		if err != nil {
			return err
		}

		if err := runtime.registerMaintenance(adminCfg.AuditRetentionDays); err != nil {
			return err
		}

		// Build the ServeMux (and set e.Server.Handler), then wrap with the
		// package-owned raw-path guard so traversal cannot clean into API routes.
		if err := e.Next(); err != nil {
			return err
		}
		if err := runtime.ctx.Err(); err != nil {
			return err
		}
		runtime.wrapHTTP()
		runtime.startObservability(registry, recorder)
		if e.App.IsBootstrapped() {
			runtime.startGatewayBackground()
		}
		started = true
		return nil
	})

	return app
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

func cleanupGatewaySessions(ctx context.Context, app core.App, now time.Time) error {
	cutoff := cleanupDateCeiling(now.Add(-7 * 24 * time.Hour))
	_, err := app.DB().NewQuery("delete from gateway_sessions where expires_at < {:cutoff} or (revoked_at is not null and revoked_at != '' and revoked_at < {:cutoff})").
		WithContext(ctx).Bind(map[string]any{"cutoff": cutoff}).Execute()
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
