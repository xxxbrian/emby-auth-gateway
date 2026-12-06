package main

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/history"
	"github.com/xxxbrian/emby-auth-gateway/internal/subtitles"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
)

// The composition root parses every validated environment setting exactly
// once, at startup, into typed values. Units are the documented ones:
// GATEWAY_ADMIN_*_DAYS are whole days, the resume keys are percentages and
// seconds, and byte budgets use the strict B/KiB/MiB/GiB quantity shape.
//
// Validation reports the key and a safe reason, never the configured value:
// operators paste secrets into the wrong variable at times. Invalid values
// keep the behavior deployments already rely on — parse-tolerated verbatim
// values still apply, silent fallbacks still fall back, module-scoped
// invalid tuning still disables only that module, and previously fatal keys
// stay fatal — but every tolerance is now loud as a warning, ahead of the
// fail-fast release.
type serviceEnv struct {
	MediaBuffer        mediaBufferEnv
	Audio              audioEnv
	Subtitles          subtitleEnv
	HistoryRetention   history.Retention
	AuditRetentionDays int
	MinResumePct       float64
	MaxResumePct       float64
	// MinResumeDurationSeconds is a duration in whole seconds, not a
	// time.ParseDuration string: that unit is the documented contract.
	MinResumeDurationSeconds float64
}

type mediaBufferEnv struct {
	Enabled    bool
	BudgetSet  bool   // explicit budget present and valid; only meaningful while enabled
	Budget     uint64 // aligned bytes
	GoMemLimit uint64 // parsed GOMEMLIMIT candidate, 0 when unset or unparseable
}

type audioEnv struct {
	Enabled    bool
	Workers    int    // 0 = the transcode manager default
	CacheBytes int64  // 0 = the transcode manager default
	CacheDir   string // empty = the default under the system temp directory
	FFmpegPath string // empty = PATH lookup
}

type subtitleEnv struct {
	Enabled    bool   // the operator asked for the module
	Invalid    bool   // invalid configuration: the module stays off, startup continues
	CacheBytes int64  // 0 = the composition root default
	Dir        string // empty = the default under the system temp directory
}

// parseServiceEnv reads every validated setting in one pass. It returns the
// typed values, one warning per tolerated invalid value, and a joined error
// for settings whose invalid values have always been fatal.
func parseServiceEnv(lookup func(string) (string, bool)) (serviceEnv, []string, error) {
	var cfg serviceEnv
	var warnings []string
	var fatal []error
	warn := func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	}

	cfg.MediaBuffer = parseMediaBufferEnv(lookup, &fatal)

	cfg.Audio = parseAudioEnv(lookup, &fatal)

	cfg.Subtitles = parseSubtitleEnv(lookup, warn)

	cfg.HistoryRetention = history.DefaultRetention()
	day := 24 * time.Hour
	for _, key := range []struct {
		name string
		dst  *time.Duration
	}{
		{"GATEWAY_ADMIN_HISTORY_MINUTE_DAYS", &cfg.HistoryRetention.Minute},
		{"GATEWAY_ADMIN_HISTORY_HOUR_DAYS", &cfg.HistoryRetention.Hour},
		{"GATEWAY_ADMIN_HISTORY_PLAYBACK_DAYS", &cfg.HistoryRetention.Playback},
		{"GATEWAY_ADMIN_HISTORY_STREAM_DAYS", &cfg.HistoryRetention.Stream},
	} {
		raw, ok := lookup(key.name)
		if !ok {
			continue
		}
		// Whole days; explicit zero keeps rows forever.
		if n, parseErr := strconv.Atoi(strings.TrimSpace(raw)); parseErr == nil && n >= 0 && n <= 36500 {
			*key.dst = time.Duration(n) * day
			continue
		}
		warn("%s is not a whole number of days between 0 and 36500; keeping the compiled default", key.name)
	}

	cfg.AuditRetentionDays = 30
	if raw := strings.TrimSpace(envValue(lookup, "GATEWAY_ADMIN_AUDIT_RETENTION_DAYS")); raw != "" {
		if n, parseErr := strconv.Atoi(raw); parseErr == nil && n > 0 {
			cfg.AuditRetentionDays = n
		} else {
			warn("GATEWAY_ADMIN_AUDIT_RETENTION_DAYS is not a positive whole number of days; keeping the compiled default")
		}
	}

	// Resume percentages and the minimum duration parsed verbatim before, so
	// out-of-range values still apply byte-for-byte; only the warning is new.
	cfg.MinResumePct = parseResumeFloat(lookup, "GATEWAY_MIN_RESUME_PCT", 0, 100, warn)
	cfg.MaxResumePct = parseResumeFloat(lookup, "GATEWAY_MAX_RESUME_PCT", 0, 100, warn)
	cfg.MinResumeDurationSeconds = parseResumeFloat(lookup, "GATEWAY_MIN_RESUME_DURATION_SECONDS", 0, 0, warn)

	return cfg, warnings, errors.Join(fatal...)
}

func envValue(lookup func(string) (string, bool), name string) string {
	value, _ := lookup(name)
	return value
}

// parseResumeFloat keeps the historical float parsing: non-numeric values
// fall back, numeric values apply verbatim. Numbers outside the documented
// unit range are warned about but preserved. A zero ceiling means no upper
// bound is documented (durations are unbounded).
func parseResumeFloat(lookup func(string) (string, bool), name string, low, high float64, warn func(string, ...any)) float64 {
	raw := strings.TrimSpace(envValue(lookup, name))
	if raw == "" {
		return 0
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		warn("%s is not a number; keeping the compiled default", name)
		return 0
	}
	if math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		warn("%s is not finite and applies verbatim for now; it will be rejected in a future release", name)
	} else if parsed < low || (high > 0 && parsed > high) {
		warn("%s is outside its documented range and applies verbatim for now; it will be rejected in a future release", name)
	}
	return parsed
}

func parseMediaBufferEnv(lookup func(string) (string, bool), fatal *[]error) mediaBufferEnv {
	var out mediaBufferEnv
	raw, present := lookup(mediaBufferEnabledEnv)
	if present {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			// The strconv error embeds the raw value; configuration errors
			// never echo operator input, so only the key is named.
			*fatal = append(*fatal, fmt.Errorf("%w: %s must be a boolean", errMediaBufferStartupConfig, mediaBufferEnabledEnv))
			return out
		}
		out.Enabled = enabled
	}
	// GOMEMLIMIT is an independent discovery input rather than one of the
	// gateway's own settings; parsing it is harmless while buffering is
	// disabled, and it is consumed only if automatic discovery ever runs.
	if raw, ok := lookup(goMemoryLimitEnv); ok {
		if candidate, valid := parseGoMemoryLimit(raw); valid {
			out.GoMemLimit = candidate
		}
	}
	if !out.Enabled {
		// Budget parsing is scoped to the enabled feature: a disabled
		// buffer never evaluates even an invalid budget.
		return out
	}
	if rawBudget, explicit := lookup(mediaBufferBudgetEnv); explicit {
		budget, err := parseExplicitMediaBufferBudget(rawBudget)
		if err != nil {
			*fatal = append(*fatal, fmt.Errorf("%w: %s: %v", errMediaBufferStartupConfig, mediaBufferBudgetEnv, err))
			return out
		}
		out.BudgetSet = true
		out.Budget = budget
	}
	return out
}

const (
	audioFFmpegPathEnv = "GATEWAY_FFMPEG_PATH"
	audioCacheDirEnv   = "GATEWAY_AUDIO_CACHE_DIR"
)

func parseAudioEnv(lookup func(string) (string, bool), fatal *[]error) audioEnv {
	var out audioEnv
	raw, present := lookup("GATEWAY_AUDIO_TRANSCODING_ENABLED")
	if !present {
		return out
	}
	enabled, err := strconv.ParseBool(raw)
	if err != nil {
		*fatal = append(*fatal, errors.New("GATEWAY_AUDIO_TRANSCODING_ENABLED must be a boolean"))
		return out
	}
	out.Enabled = enabled
	if !enabled {
		return out
	}
	if value, ok := lookup(audioCacheDirEnv); ok {
		if strings.TrimSpace(value) == "" {
			*fatal = append(*fatal, errors.New(audioCacheDirEnv+" is empty"))
		} else {
			out.CacheDir = value
		}
	}
	if value, ok := lookup(audioFFmpegPathEnv); ok {
		if strings.TrimSpace(value) == "" {
			*fatal = append(*fatal, errors.New(audioFFmpegPathEnv+" is empty"))
		} else {
			out.FFmpegPath = value
		}
	}
	if value, ok := lookup("GATEWAY_AUDIO_TRANSCODING_WORKERS"); ok {
		workers, atoiErr := strconv.Atoi(value)
		if atoiErr != nil || workers < 1 || workers > 32 {
			*fatal = append(*fatal, errors.New("GATEWAY_AUDIO_TRANSCODING_WORKERS must be between 1 and 32"))
		} else {
			out.Workers = workers
		}
	}
	if value, ok := lookup("GATEWAY_AUDIO_CACHE_BUDGET"); ok {
		number, multiplier, valid := splitStrictByteQuantity(value)
		bytes, validProduct := multiplyByteQuantity(number, multiplier)
		if !valid || !validProduct || bytes < 16<<20 || bytes > 1<<50 {
			*fatal = append(*fatal, errors.New("GATEWAY_AUDIO_CACHE_BUDGET must be between 16MiB and 1PiB, using B, KiB, MiB or GiB"))
		} else {
			out.CacheBytes = int64(bytes)
		}
	}
	return out
}

func parseSubtitleEnv(lookup func(string) (string, bool), warn func(string, ...any)) subtitleEnv {
	var out subtitleEnv
	raw, present := lookup("GATEWAY_WEB_SUBTITLES_ENABLED")
	if !present {
		return out
	}
	enabled, err := strconv.ParseBool(raw)
	if err != nil {
		// A non-boolean enablement flag used to disable the module as an
		// invalid configuration; it now also warns.
		warn("GATEWAY_WEB_SUBTITLES_ENABLED is not a boolean; Web subtitle recovery stays disabled")
		out.Invalid = true
		return out
	}
	out.Enabled = enabled
	if !enabled {
		return out
	}
	invalid := false
	if dir, exists := lookup("GATEWAY_SUBTITLE_CACHE_DIR"); exists {
		if strings.TrimSpace(dir) == "" {
			warn("GATEWAY_SUBTITLE_CACHE_DIR must not be empty; Web subtitle recovery stays disabled")
			invalid = true
		} else {
			out.Dir = dir
		}
	}
	if raw, exists := lookup("GATEWAY_SUBTITLE_CACHE_BUDGET"); exists {
		number, multiplier, valid := splitStrictByteQuantity(raw)
		bytes, productValid := multiplyByteQuantity(number, multiplier)
		if !valid || !productValid || bytes < 1<<20 || bytes > 16<<30 {
			warn("GATEWAY_SUBTITLE_CACHE_BUDGET must be between 1MiB and 16GiB; Web subtitle recovery stays disabled")
			invalid = true
		} else {
			out.CacheBytes = int64(bytes)
		}
	}
	out.Invalid = invalid
	return out
}

// serviceEnvDeps supplies the two inputs service configuration needs: the
// process environment (parsed once) and the machine facts automatic media
// buffer discovery reads.
type serviceEnvDeps struct {
	LookupEnv func(string) (string, bool)
	Machine   mediaBufferMachineDeps
}

func productionServiceEnvDeps() serviceEnvDeps {
	return serviceEnvDeps{LookupEnv: os.LookupEnv, Machine: productionMediaBufferMachineDeps()}
}

// transcodeConfig derives the audio conversion config. Zero values keep the
// transcode manager's own compiled defaults; the cache directory default
// lives here, at the composition root, as before.
func (a audioEnv) transcodeConfig(bootID string) (transcode.Config, bool) {
	cfg := transcode.Config{BootID: bootID}
	if !a.Enabled {
		return cfg, false
	}
	cfg.Workers = a.Workers
	cfg.CacheBytes = a.CacheBytes
	cfg.CacheDir = a.CacheDir
	if cfg.CacheDir == "" {
		cfg.CacheDir = filepath.Join(os.TempDir(), "emby-gateway-audio-cache")
	}
	cfg.FFmpegPath = a.FFmpegPath
	return cfg, true
}

// subtitleConfig derives the Web subtitle recovery config with the compiled
// defaults the composition root has always supplied.
func (s subtitleEnv) subtitleConfig(bootID string) (subtitles.Config, bool) {
	cfg := subtitles.Config{BootID: bootID, Workers: 1, PrepareTimeout: 1500 * time.Millisecond,
		WorkTimeout: 30 * time.Second, CacheBytes: 128 << 20}
	if !s.Enabled {
		return cfg, false
	}
	if s.CacheBytes != 0 {
		cfg.CacheBytes = s.CacheBytes
	}
	cfg.Dir = s.Dir
	if cfg.Dir == "" {
		cfg.Dir = filepath.Join(os.TempDir(), "emby-gateway-subtitles")
	}
	return cfg, true
}
