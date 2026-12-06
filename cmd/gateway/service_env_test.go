package main

import (
	"strings"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/history"
)

func lookupEnv(env map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) { v, ok := env[key]; return v, ok }
}

func parseEnv(t *testing.T, env map[string]string) (serviceEnv, []string, error) {
	t.Helper()
	return parseServiceEnv(lookupEnv(env))
}

func warningsFor(warnings []string, key string) []string {
	var out []string
	for _, w := range warnings {
		if strings.Contains(w, key) {
			out = append(out, w)
		}
	}
	return out
}

func TestServiceEnvDefaults(t *testing.T) {
	cfg, warnings, err := parseEnv(t, nil)
	if err != nil || len(warnings) != 0 {
		t.Fatalf("defaults: err=%v warnings=%v", err, warnings)
	}
	if cfg.MinResumePct != 0 || cfg.MaxResumePct != 0 || cfg.MinResumeDurationSeconds != 0 {
		t.Fatalf("resume defaults: %+v", cfg)
	}
	if cfg.AuditRetentionDays != 30 {
		t.Fatalf("audit retention = %d, want 30", cfg.AuditRetentionDays)
	}
	day := 24 * time.Hour
	want := history.DefaultRetention()
	if cfg.HistoryRetention != want {
		t.Fatalf("retention = %+v, want %+v", cfg.HistoryRetention, want)
	}
	if cfg.HistoryRetention.Minute != 30*day || cfg.HistoryRetention.Stream != 90*day {
		t.Fatalf("retention units broken: %+v", cfg.HistoryRetention)
	}
	if cfg.MediaBuffer.Enabled || cfg.Audio.Enabled || cfg.Subtitles.Enabled {
		t.Fatalf("features enabled by default: %+v", cfg)
	}
}

func TestServiceEnvInvalidValuesWarnAndKeepCompatibility(t *testing.T) {
	env := map[string]string{
		// Negative or non-numeric retention previously fell back silently.
		"GATEWAY_ADMIN_HISTORY_PLAYBACK_DAYS": "-3",
		"GATEWAY_ADMIN_HISTORY_STREAM_DAYS":   "junk-value-1",
		"GATEWAY_ADMIN_AUDIT_RETENTION_DAYS":  "junk-value-2",
		// Non-numeric resume floats previously fell back to 0 silently.
		"GATEWAY_MIN_RESUME_PCT": "junk-value-3",
	}
	cfg, warnings, err := parseEnv(t, env)
	if err != nil {
		t.Fatalf("warn-only keys must not fail startup: %v", err)
	}
	day := 24 * time.Hour
	if cfg.HistoryRetention.Playback != 0 || cfg.HistoryRetention.Stream != 90*day {
		t.Fatalf("invalid retention did not keep its fallback: %+v", cfg.HistoryRetention)
	}
	if cfg.AuditRetentionDays != 30 {
		t.Fatalf("invalid audit retention = %d, want fallback 30", cfg.AuditRetentionDays)
	}
	if cfg.MinResumePct != 0 {
		t.Fatalf("invalid resume pct = %v, want fallback 0", cfg.MinResumePct)
	}
	for _, key := range []string{
		"GATEWAY_ADMIN_HISTORY_PLAYBACK_DAYS",
		"GATEWAY_ADMIN_HISTORY_STREAM_DAYS",
		"GATEWAY_ADMIN_AUDIT_RETENTION_DAYS",
		"GATEWAY_MIN_RESUME_PCT",
	} {
		if len(warningsFor(warnings, key)) != 1 {
			t.Fatalf("%s: warnings = %v, want exactly one naming the key", key, warnings)
		}
	}
}

func TestServiceEnvWarningsNeverEchoConfiguredValues(t *testing.T) {
	// Invalid values may be operator-supplied junk or paste accidents
	// carrying secrets; warnings name keys and reasons, never values.
	const secret = "hunter2-secret-ish"
	env := map[string]string{
		"GATEWAY_ADMIN_HISTORY_STREAM_DAYS":   secret,
		"GATEWAY_AUDIO_TRANSCODING_ENABLED":   "true",
		"GATEWAY_AUDIO_TRANSCODING_WORKERS":   secret,
		"GATEWAY_MEDIA_BUFFER_ENABLED":        secret,
		"GATEWAY_WEB_SUBTITLES_ENABLED":       "true",
		"GATEWAY_SUBTITLE_CACHE_BUDGET":       secret,
		"GATEWAY_MIN_RESUME_DURATION_SECONDS": secret,
	}
	_, warnings, err := parseServiceEnv(lookupEnv(env))
	for _, warning := range warnings {
		if strings.Contains(warning, secret) {
			t.Fatalf("warning echoes the invalid value: %q", warning)
		}
	}
	if err != nil && strings.Contains(err.Error(), secret) {
		t.Fatalf("fatal error echoes the invalid value: %q", err)
	}
}

func TestServiceEnvOutOfRangeVerbatimValuesWarnButArePreserved(t *testing.T) {
	// Values that parsed and applied verbatim before must keep applying:
	// tightening them to a fallback would silently change existing
	// deployments. They surface as warnings instead.
	cfg, warnings, err := parseEnv(t, map[string]string{
		"GATEWAY_MIN_RESUME_PCT":              "-5",
		"GATEWAY_MAX_RESUME_PCT":              "250",
		"GATEWAY_MIN_RESUME_DURATION_SECONDS": "-30",
	})
	if err != nil {
		t.Fatalf("verbatim-tolerated values must not fail startup: %v", err)
	}
	if cfg.MinResumePct != -5 || cfg.MaxResumePct != 250 || cfg.MinResumeDurationSeconds != -30 {
		t.Fatalf("verbatim values not preserved: %+v", cfg)
	}
	for _, key := range []string{"GATEWAY_MIN_RESUME_PCT", "GATEWAY_MAX_RESUME_PCT", "GATEWAY_MIN_RESUME_DURATION_SECONDS"} {
		if len(warningsFor(warnings, key)) != 1 {
			t.Fatalf("%s: warnings = %v", key, warnings)
		}
	}
}

func TestServiceEnvExplicitZeroSemantics(t *testing.T) {
	cfg, warnings, err := parseEnv(t, map[string]string{
		"GATEWAY_MIN_RESUME_PCT":             "0",
		"GATEWAY_ADMIN_HISTORY_MINUTE_DAYS":  "0",
		"GATEWAY_ADMIN_HISTORY_STREAM_DAYS":  "0",
		"GATEWAY_ADMIN_AUDIT_RETENTION_DAYS": "0",
		"GATEWAY_AUDIO_TRANSCODING_ENABLED":  "true",
		"GATEWAY_AUDIO_TRANSCODING_WORKERS":  "0",
		"GATEWAY_MEDIA_BUFFER_ENABLED":       "true",
		"GATEWAY_MEDIA_BUFFER_BUDGET":        "0B",
		"GATEWAY_WEB_SUBTITLES_ENABLED":      "true",
		"GATEWAY_SUBTITLE_CACHE_BUDGET":      "0B",
	})
	// Retention zero means "keep forever" and is not a warning.
	if cfg.HistoryRetention.Minute != 0 || cfg.HistoryRetention.Stream != 0 {
		t.Fatalf("retention zero = %+v, want forever", cfg.HistoryRetention)
	}
	if len(warningsFor(warnings, "GATEWAY_ADMIN_HISTORY_MINUTE_DAYS")) != 0 {
		t.Fatalf("explicit-zero retention warned: %v", warnings)
	}
	// Audit retention zero is invalid and keeps the 30-day fallback.
	if cfg.AuditRetentionDays != 30 {
		t.Fatalf("audit retention zero = %d, want 30", cfg.AuditRetentionDays)
	}
	if len(warningsFor(warnings, "GATEWAY_ADMIN_AUDIT_RETENTION_DAYS")) != 1 {
		t.Fatalf("audit retention zero did not warn: %v", warnings)
	}
	// Workers, media buffer budget and subtitle budget zero stay fatal or
	// feature-invalid exactly as before.
	if err == nil || !strings.Contains(err.Error(), "GATEWAY_AUDIO_TRANSCODING_WORKERS") || !strings.Contains(err.Error(), "GATEWAY_MEDIA_BUFFER_BUDGET") {
		t.Fatalf("fatal zero values missing from error: %v", err)
	}
	if !cfg.Subtitles.Invalid {
		t.Fatalf("invalid subtitle budget did not disable the module: %+v", cfg.Subtitles)
	}
}

func TestServiceEnvAudioConfig(t *testing.T) {
	cfg, warnings, err := parseEnv(t, map[string]string{
		"GATEWAY_AUDIO_TRANSCODING_ENABLED": "true",
		"GATEWAY_AUDIO_TRANSCODING_WORKERS": "8",
		"GATEWAY_AUDIO_CACHE_BUDGET":        "2GiB",
		"GATEWAY_AUDIO_CACHE_DIR":           "/cache",
		"GATEWAY_FFMPEG_PATH":               "/opt/ffmpeg",
	})
	if err != nil || len(warnings) != 0 {
		t.Fatalf("valid audio config: err=%v warnings=%v", err, warnings)
	}
	if !cfg.Audio.Enabled {
		t.Fatalf("audio not enabled: %+v", cfg.Audio)
	}
	if cfg.Audio.Workers != 8 || cfg.Audio.CacheBytes != 2<<30 || cfg.Audio.CacheDir != "/cache" || cfg.Audio.FFmpegPath != "/opt/ffmpeg" {
		t.Fatalf("audio config = %+v", cfg.Audio)
	}

	// Tuning is scoped to the enabled feature: disabled audio ignores even
	// invalid tuning without a warning or error.
	cfg, warnings, err = parseEnv(t, map[string]string{
		"GATEWAY_AUDIO_TRANSCODING_ENABLED": "false",
		"GATEWAY_AUDIO_CACHE_BUDGET":        "bad",
		"GATEWAY_AUDIO_CACHE_DIR":           " ",
	})
	if err != nil || len(warnings) != 0 || cfg.Audio.Enabled {
		t.Fatalf("disabled audio evaluated tuning: %+v warnings=%v err=%v", cfg.Audio, warnings, err)
	}
}

func TestServiceEnvAudioFatalKeys(t *testing.T) {
	with := func(key, value string) map[string]string {
		env := map[string]string{"GATEWAY_AUDIO_TRANSCODING_ENABLED": "true"}
		env[key] = value
		return env
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		key  string
	}{
		{"enablement not boolean", map[string]string{"GATEWAY_AUDIO_TRANSCODING_ENABLED": "junk"}, "GATEWAY_AUDIO_TRANSCODING_ENABLED"},
		{"workers out of range", with("GATEWAY_AUDIO_TRANSCODING_WORKERS", "33"), "GATEWAY_AUDIO_TRANSCODING_WORKERS"},
		{"workers not numeric", with("GATEWAY_AUDIO_TRANSCODING_WORKERS", "junk"), "GATEWAY_AUDIO_TRANSCODING_WORKERS"},
		{"cache budget too small", with("GATEWAY_AUDIO_CACHE_BUDGET", "1MiB"), "GATEWAY_AUDIO_CACHE_BUDGET"},
		{"cache budget shape", with("GATEWAY_AUDIO_CACHE_BUDGET", "1024"), "GATEWAY_AUDIO_CACHE_BUDGET"},
		{"cache dir empty", with("GATEWAY_AUDIO_CACHE_DIR", "  "), "GATEWAY_AUDIO_CACHE_DIR"},
		{"ffmpeg path empty", with("GATEWAY_FFMPEG_PATH", " "), "GATEWAY_FFMPEG_PATH"},
	} {

		t.Run(tc.name, func(t *testing.T) {
			_, _, err := parseEnv(t, tc.env)
			if err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("error = %v, want fatal naming %s", err, tc.key)
			}
		})
	}
}

func TestServiceEnvSubtitleConfig(t *testing.T) {
	cfg, warnings, err := parseEnv(t, map[string]string{
		"GATEWAY_WEB_SUBTITLES_ENABLED": "true",
		"GATEWAY_SUBTITLE_CACHE_BUDGET": "32MiB",
		"GATEWAY_SUBTITLE_CACHE_DIR":    "/subs",
	})
	if err != nil || len(warnings) != 0 {
		t.Fatalf("valid subtitle config: err=%v warnings=%v", err, warnings)
	}
	if !cfg.Subtitles.Enabled || cfg.Subtitles.Invalid {
		t.Fatalf("subtitles not enabled: %+v", cfg.Subtitles)
	}
	if cfg.Subtitles.CacheBytes != 32<<20 || cfg.Subtitles.Dir != "/subs" {
		t.Fatalf("subtitle config = %+v", cfg.Subtitles)
	}

	// Optional invalid tuning disables only this module: startup continues,
	// the operator gets a warning, and the requested enabled mode survives.
	cfg, warnings, err = parseEnv(t, map[string]string{
		"GATEWAY_WEB_SUBTITLES_ENABLED": "true",
		"GATEWAY_SUBTITLE_CACHE_BUDGET": "50GiB",
	})
	if err != nil {
		t.Fatalf("subtitle tuning must never be fatal: %v", err)
	}
	if !cfg.Subtitles.Enabled || !cfg.Subtitles.Invalid {
		t.Fatalf("invalid tuning did not keep requested mode: %+v", cfg.Subtitles)
	}
	if len(warningsFor(warnings, "GATEWAY_SUBTITLE_CACHE_BUDGET")) != 1 {
		t.Fatalf("invalid tuning did not warn: %v", warnings)
	}

	// Disabled subtitles ignore invalid tuning entirely.
	cfg, warnings, err = parseEnv(t, map[string]string{"GATEWAY_SUBTITLE_CACHE_BUDGET": "invalid"})
	if err != nil || len(warnings) != 0 || cfg.Subtitles.Enabled || cfg.Subtitles.Invalid {
		t.Fatalf("disabled subtitles evaluated tuning: %+v warnings=%v err=%v", cfg.Subtitles, warnings, err)
	}
}

func TestServiceEnvMediaBufferParse(t *testing.T) {
	cfg, warnings, err := parseEnv(t, map[string]string{
		"GATEWAY_MEDIA_BUFFER_ENABLED": "true",
		"GATEWAY_MEDIA_BUFFER_BUDGET":  "33KiB",
	})
	if err != nil || len(warnings) != 0 {
		t.Fatalf("valid media buffer config: err=%v warnings=%v", err, warnings)
	}
	if !cfg.MediaBuffer.Enabled || !cfg.MediaBuffer.BudgetSet || cfg.MediaBuffer.Budget != 32<<10 {
		t.Fatalf("media buffer = %+v", cfg.MediaBuffer)
	}

	// Invalid enablement and invalid explicit budgets stay fatal.
	_, _, err = parseEnv(t, map[string]string{"GATEWAY_MEDIA_BUFFER_ENABLED": "yes"})
	if err == nil || !strings.Contains(err.Error(), "GATEWAY_MEDIA_BUFFER_ENABLED") {
		t.Fatalf("invalid enablement error = %v", err)
	}
	_, _, err = parseEnv(t, map[string]string{"GATEWAY_MEDIA_BUFFER_ENABLED": "true", "GATEWAY_MEDIA_BUFFER_BUDGET": "32767B"})
	if err == nil || !strings.Contains(err.Error(), "GATEWAY_MEDIA_BUFFER_BUDGET") {
		t.Fatalf("invalid budget error = %v", err)
	}

	// Disabled buffering never evaluates the budget, valid or invalid.
	_, warnings, err = parseEnv(t, map[string]string{
		"GATEWAY_MEDIA_BUFFER_ENABLED": "false",
		"GATEWAY_MEDIA_BUFFER_BUDGET":  "junk",
	})
	if err != nil || len(warnings) != 0 {
		t.Fatalf("disabled buffer evaluated its budget: warnings=%v err=%v", warnings, err)
	}

	// GOMEMLIMIT feeds automatic discovery when it parses.
	cfg, _, err = parseEnv(t, map[string]string{
		"GATEWAY_MEDIA_BUFFER_ENABLED": "true",
		"GOMEMLIMIT":                   "1GiB",
	})
	if err != nil || cfg.MediaBuffer.GoMemLimit != 1<<30 {
		t.Fatalf("gomemlimit = %d err=%v", cfg.MediaBuffer.GoMemLimit, err)
	}
	cfg, _, err = parseEnv(t, map[string]string{
		"GATEWAY_MEDIA_BUFFER_ENABLED": "true",
		"GOMEMLIMIT":                   "junk",
	})
	if err != nil || cfg.MediaBuffer.GoMemLimit != 0 {
		t.Fatalf("invalid gomemlimit = %d err=%v", cfg.MediaBuffer.GoMemLimit, err)
	}
}

func TestServiceEnvReadsEachKeyOnce(t *testing.T) {
	counts := map[string]int{}
	lookup := func(key string) (string, bool) {
		counts[key]++
		return "", false
	}
	if _, _, err := parseServiceEnv(lookup); err != nil {
		t.Fatal(err)
	}
	for key, n := range counts {
		if n != 1 {
			t.Fatalf("%s looked up %d times", key, n)
		}
	}
	for _, key := range []string{
		"GATEWAY_MEDIA_BUFFER_ENABLED", "GATEWAY_AUDIO_TRANSCODING_ENABLED",
		"GATEWAY_WEB_SUBTITLES_ENABLED", "GATEWAY_ADMIN_AUDIT_RETENTION_DAYS",
		"GATEWAY_MIN_RESUME_PCT", "GATEWAY_ADMIN_HISTORY_MINUTE_DAYS",
	} {
		if counts[key] != 1 {
			t.Fatalf("%s never parsed in the single pass: %v", key, counts)
		}
	}
}

func TestServiceEnvHistoryRetentionValues(t *testing.T) {
	cfg, warnings, err := parseEnv(t, map[string]string{
		"GATEWAY_ADMIN_HISTORY_MINUTE_DAYS":   "7",
		"GATEWAY_ADMIN_HISTORY_HOUR_DAYS":     "0",
		"GATEWAY_ADMIN_HISTORY_PLAYBACK_DAYS": "36500",
		"GATEWAY_ADMIN_AUDIT_RETENTION_DAYS":  "14",
	})
	if err != nil || len(warnings) != 0 {
		t.Fatalf("valid retention: err=%v warnings=%v", err, warnings)
	}
	day := 24 * time.Hour
	if cfg.HistoryRetention.Minute != 7*day || cfg.HistoryRetention.Hour != 0 || cfg.HistoryRetention.Playback != 36500*day {
		t.Fatalf("retention = %+v", cfg.HistoryRetention)
	}
	if cfg.AuditRetentionDays != 14 {
		t.Fatalf("audit retention = %d, want 14", cfg.AuditRetentionDays)
	}
	// Beyond the documented ceiling keeps the fallback and warns.
	cfg, warnings, err = parseEnv(t, map[string]string{"GATEWAY_ADMIN_HISTORY_MINUTE_DAYS": "36501"})
	if err != nil || cfg.HistoryRetention.Minute != 30*day || len(warningsFor(warnings, "GATEWAY_ADMIN_HISTORY_MINUTE_DAYS")) != 1 {
		t.Fatalf("over-ceiling retention = %+v warnings=%v err=%v", cfg.HistoryRetention, warnings, err)
	}
}
