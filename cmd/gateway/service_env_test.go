package main

import (
	"math"
	"os"
	"path/filepath"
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

func warningsFor(warnings []string, key string) (out []string) {
	for _, w := range warnings {
		if strings.Contains(w, key) {
			out = append(out, w)
		}
	}
	return out
}

func TestServiceEnvTable(t *testing.T) {
	day := 24 * time.Hour
	for _, tc := range []struct {
		name     string
		env      map[string]string
		errKeys  []string // fatal error must name each key; nil means no fatal error
		warnKeys []string // each key must have exactly one warning; no other keys may warn
		check    func(t *testing.T, cfg serviceEnv)
	}{
		{name: "defaults", check: func(t *testing.T, cfg serviceEnv) {
			if cfg.WebAssetsDir != "" || cfg.PublicURL != "" || cfg.ServerID != "emby-auth-gateway" {
				t.Fatalf("unexpected Web or server defaults: %+v", cfg)
			}
			if cfg.MinResumePct != 0 || cfg.MaxResumePct != 0 || cfg.MinResumeDurationSeconds != 0 ||
				cfg.AuditRetentionDays != 30 || cfg.MediaBuffer.Enabled || cfg.Audio.Enabled || cfg.Subtitles.Enabled {
				t.Fatalf("defaults: %+v", cfg)
			}
			if cfg.HistoryRetention != history.DefaultRetention() || cfg.HistoryRetention.Minute != 30*day || cfg.HistoryRetention.Stream != 90*day {
				t.Fatalf("retention = %+v", cfg.HistoryRetention)
			}
		}},
		{name: "Web and proxy settings",
			env: map[string]string{
				"GATEWAY_WEB_ASSETS_DIR": "  /tmp/assets  ",
				"GATEWAY_PUBLIC_URL":     "https://gateway.example.test/",
				"GATEWAY_SERVER_ID":      " custom-server ",
			},
			check: func(t *testing.T, cfg serviceEnv) {
				if cfg.WebAssetsDir != "/tmp/assets" || cfg.PublicURL != "https://gateway.example.test/" || cfg.ServerID != "custom-server" {
					t.Fatalf("unexpected Web or server settings: %+v", cfg)
				}
			}},
		{name: "invalid values warn and keep their fallbacks",
			env: map[string]string{
				"GATEWAY_ADMIN_HISTORY_PLAYBACK_DAYS": "-3", "GATEWAY_ADMIN_HISTORY_STREAM_DAYS": "junk-value-1",
				"GATEWAY_ADMIN_AUDIT_RETENTION_DAYS": "junk-value-2", "GATEWAY_MIN_RESUME_PCT": "junk-value-3",
				"GATEWAY_ADMIN_HISTORY_MINUTE_DAYS": "36501", // beyond the documented ceiling
			},
			warnKeys: []string{"GATEWAY_ADMIN_HISTORY_PLAYBACK_DAYS", "GATEWAY_ADMIN_HISTORY_STREAM_DAYS", "GATEWAY_ADMIN_AUDIT_RETENTION_DAYS", "GATEWAY_MIN_RESUME_PCT", "GATEWAY_ADMIN_HISTORY_MINUTE_DAYS"},
			check: func(t *testing.T, cfg serviceEnv) {
				if cfg.HistoryRetention.Minute != 30*day || cfg.HistoryRetention.Playback != 0 || cfg.HistoryRetention.Stream != 90*day || cfg.AuditRetentionDays != 30 || cfg.MinResumePct != 0 {
					t.Fatalf("invalid values did not keep their fallbacks: %+v", cfg)
				}
			}},
		{name: "out-of-range verbatim values warn but are preserved",
			env:      map[string]string{"GATEWAY_MIN_RESUME_PCT": "-5", "GATEWAY_MAX_RESUME_PCT": "250", "GATEWAY_MIN_RESUME_DURATION_SECONDS": "-30"},
			warnKeys: []string{"GATEWAY_MIN_RESUME_PCT", "GATEWAY_MAX_RESUME_PCT", "GATEWAY_MIN_RESUME_DURATION_SECONDS"},
			check: func(t *testing.T, cfg serviceEnv) {
				if cfg.MinResumePct != -5 || cfg.MaxResumePct != 250 || cfg.MinResumeDurationSeconds != -30 {
					t.Fatalf("verbatim values not preserved: %+v", cfg)
				}
			}},
		{name: "non-finite resume values warn by key and are preserved",
			env:      map[string]string{"GATEWAY_MIN_RESUME_PCT": "NaN", "GATEWAY_MIN_RESUME_DURATION_SECONDS": "+Inf"},
			warnKeys: []string{"GATEWAY_MIN_RESUME_PCT", "GATEWAY_MIN_RESUME_DURATION_SECONDS"},
			check: func(t *testing.T, cfg serviceEnv) {
				if !math.IsNaN(cfg.MinResumePct) || !math.IsInf(cfg.MinResumeDurationSeconds, 1) {
					t.Fatalf("non-finite values not preserved: %+v", cfg)
				}
			}},
		{name: "explicit zero keeps its per-key meaning",
			env: map[string]string{
				"GATEWAY_ADMIN_HISTORY_MINUTE_DAYS": "0", "GATEWAY_ADMIN_HISTORY_STREAM_DAYS": "0", "GATEWAY_ADMIN_AUDIT_RETENTION_DAYS": "0",
				"GATEWAY_AUDIO_TRANSCODING_ENABLED": "true", "GATEWAY_AUDIO_TRANSCODING_WORKERS": "0",
				"GATEWAY_MEDIA_BUFFER_ENABLED": "true", "GATEWAY_MEDIA_BUFFER_BUDGET": "0B",
				"GATEWAY_WEB_SUBTITLES_ENABLED": "true", "GATEWAY_SUBTITLE_CACHE_BUDGET": "0B",
			},
			errKeys:  []string{"GATEWAY_AUDIO_TRANSCODING_WORKERS", "GATEWAY_MEDIA_BUFFER_BUDGET"},
			warnKeys: []string{"GATEWAY_ADMIN_AUDIT_RETENTION_DAYS", "GATEWAY_SUBTITLE_CACHE_BUDGET"},
			// Retention zero means keep forever without a warning; audit zero
			// falls back to 30 days; feature zeros stay fatal or module-invalid.
			check: func(t *testing.T, cfg serviceEnv) {
				if cfg.HistoryRetention.Minute != 0 || cfg.HistoryRetention.Stream != 0 {
					t.Fatalf("retention zero = %+v, want forever", cfg.HistoryRetention)
				}
				if cfg.AuditRetentionDays != 30 || !cfg.Subtitles.Invalid {
					t.Fatalf("zero semantics: audit=%d subtitles=%+v", cfg.AuditRetentionDays, cfg.Subtitles)
				}
			}},
		{name: "disabled features never evaluate invalid tuning",
			env: map[string]string{
				"GATEWAY_AUDIO_TRANSCODING_ENABLED": "f", "GATEWAY_AUDIO_CACHE_BUDGET": "bad", "GATEWAY_AUDIO_CACHE_DIR": " ",
				"GATEWAY_WEB_SUBTITLES_ENABLED": "FALSE", "GATEWAY_SUBTITLE_CACHE_BUDGET": "invalid", "GATEWAY_MEDIA_BUFFER_ENABLED": "0", "GATEWAY_MEDIA_BUFFER_BUDGET": "junk",
			},
			check: func(t *testing.T, cfg serviceEnv) {
				if cfg.Audio.Enabled || cfg.Subtitles.Enabled || cfg.Subtitles.Invalid || cfg.MediaBuffer.Enabled {
					t.Fatalf("disabled features evaluated tuning: %+v", cfg)
				}
			}},
		{name: "invalid optional subtitle tuning disables only the module",
			env:      map[string]string{"GATEWAY_WEB_SUBTITLES_ENABLED": "true", "GATEWAY_SUBTITLE_CACHE_BUDGET": "50GiB"},
			warnKeys: []string{"GATEWAY_SUBTITLE_CACHE_BUDGET"},
			check: func(t *testing.T, cfg serviceEnv) {
				if !cfg.Subtitles.Enabled || !cfg.Subtitles.Invalid {
					t.Fatalf("invalid tuning did not keep requested mode: %+v", cfg.Subtitles)
				}
			}},
		{name: "empty optional subtitle enablement warns and disables only the module",
			env:      map[string]string{"GATEWAY_WEB_SUBTITLES_ENABLED": ""},
			warnKeys: []string{"GATEWAY_WEB_SUBTITLES_ENABLED"},
			check: func(t *testing.T, cfg serviceEnv) {
				if cfg.Subtitles.Enabled || !cfg.Subtitles.Invalid {
					t.Fatalf("empty enablement: %+v", cfg.Subtitles)
				}
			}},
		{name: "non-boolean subtitle enablement disables only the module",
			env:      map[string]string{"GATEWAY_WEB_SUBTITLES_ENABLED": " true"},
			warnKeys: []string{"GATEWAY_WEB_SUBTITLES_ENABLED"},
			check: func(t *testing.T, cfg serviceEnv) {
				if cfg.Subtitles.Enabled || !cfg.Subtitles.Invalid {
					t.Fatalf("non-boolean enablement: %+v", cfg.Subtitles)
				}
			}},
		{name: "gomemlimit feeds automatic discovery when it parses",
			env: map[string]string{"GATEWAY_MEDIA_BUFFER_ENABLED": "true", "GOMEMLIMIT": "1GiB"},
			check: func(t *testing.T, cfg serviceEnv) {
				if cfg.MediaBuffer.GoMemLimit != 1<<30 {
					t.Fatalf("gomemlimit = %d", cfg.MediaBuffer.GoMemLimit)
				}
				// Junk values are dropped at the same boundary.
				if cfg, warnings, err := parseEnv(t, map[string]string{"GATEWAY_MEDIA_BUFFER_ENABLED": "true", "GOMEMLIMIT": "junk"}); err != nil || len(warnings) != 0 || cfg.MediaBuffer.GoMemLimit != 0 {
					t.Fatalf("invalid gomemlimit = %+v warnings=%v err=%v", cfg.MediaBuffer, warnings, err)
				}
			}},
		{name: "valid values parse to typed config with their units",
			env: map[string]string{
				"GATEWAY_AUDIO_TRANSCODING_ENABLED": "1", "GATEWAY_AUDIO_TRANSCODING_WORKERS": "8",
				"GATEWAY_AUDIO_CACHE_BUDGET": "2GiB", "GATEWAY_AUDIO_CACHE_DIR": "/cache", "GATEWAY_FFMPEG_PATH": "/opt/ffmpeg",
				"GATEWAY_WEB_SUBTITLES_ENABLED": "t", "GATEWAY_SUBTITLE_CACHE_BUDGET": "32MiB", "GATEWAY_SUBTITLE_CACHE_DIR": "/subs",
				"GATEWAY_MEDIA_BUFFER_ENABLED": "TRUE", "GATEWAY_MEDIA_BUFFER_BUDGET": "33KiB",
				"GATEWAY_ADMIN_HISTORY_MINUTE_DAYS": "7", "GATEWAY_ADMIN_HISTORY_HOUR_DAYS": "0",
				"GATEWAY_ADMIN_HISTORY_PLAYBACK_DAYS": "36500", "GATEWAY_ADMIN_AUDIT_RETENTION_DAYS": "14",
				"GATEWAY_MIN_RESUME_PCT": "5", "GATEWAY_MAX_RESUME_PCT": "90", "GATEWAY_MIN_RESUME_DURATION_SECONDS": "120",
			},
			check: func(t *testing.T, cfg serviceEnv) {
				if !cfg.Audio.Enabled || cfg.Audio.Workers != 8 || cfg.Audio.CacheBytes != 2<<30 || cfg.Audio.CacheDir != "/cache" || cfg.Audio.FFmpegPath != "/opt/ffmpeg" {
					t.Fatalf("audio config = %+v", cfg.Audio)
				}
				if !cfg.Subtitles.Enabled || cfg.Subtitles.Invalid || cfg.Subtitles.CacheBytes != 32<<20 || cfg.Subtitles.Dir != "/subs" ||
					!cfg.MediaBuffer.Enabled || !cfg.MediaBuffer.BudgetSet || cfg.MediaBuffer.Budget != 32<<10 {
					t.Fatalf("subtitles=%+v media buffer=%+v", cfg.Subtitles, cfg.MediaBuffer)
				}
				if cfg.HistoryRetention.Minute != 7*day || cfg.HistoryRetention.Hour != 0 || cfg.HistoryRetention.Playback != 36500*day || cfg.AuditRetentionDays != 14 ||
					cfg.MinResumePct != 5 || cfg.MaxResumePct != 90 || cfg.MinResumeDurationSeconds != 120 {
					t.Fatalf("scalars = %+v", cfg)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, warnings, err := parseEnv(t, tc.env)
			if tc.errKeys == nil && err != nil {
				t.Fatalf("unexpected fatal error: %v", err)
			}
			for _, key := range tc.errKeys {
				if err == nil || !strings.Contains(err.Error(), key) {
					t.Fatalf("error = %v, want fatal naming %s", err, key)
				}
			}
			for _, key := range tc.warnKeys {
				if len(warningsFor(warnings, key)) != 1 {
					t.Fatalf("%s: warnings = %v, want exactly one naming the key", key, warnings)
				}
			}
			if len(tc.warnKeys) != len(warnings) {
				t.Fatalf("warnings = %v, want exactly the keys %v", warnings, tc.warnKeys)
			}
			if tc.check != nil {
				tc.check(t, cfg)
			}
		})
	}
}

func TestServiceEnvFatalKeys(t *testing.T) {
	with := func(key, value string) map[string]string {
		return map[string]string{"GATEWAY_AUDIO_TRANSCODING_ENABLED": "true", key: value}
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		key  string
	}{
		{"audio enablement not boolean", map[string]string{"GATEWAY_AUDIO_TRANSCODING_ENABLED": "junk"}, "GATEWAY_AUDIO_TRANSCODING_ENABLED"},
		{"audio enablement empty", map[string]string{"GATEWAY_AUDIO_TRANSCODING_ENABLED": ""}, "GATEWAY_AUDIO_TRANSCODING_ENABLED"},
		{"audio enablement whitespace rejected", map[string]string{"GATEWAY_AUDIO_TRANSCODING_ENABLED": "true "}, "GATEWAY_AUDIO_TRANSCODING_ENABLED"},
		{"audio workers out of range", with("GATEWAY_AUDIO_TRANSCODING_WORKERS", "33"), "GATEWAY_AUDIO_TRANSCODING_WORKERS"},
		{"audio workers not numeric", with("GATEWAY_AUDIO_TRANSCODING_WORKERS", "junk"), "GATEWAY_AUDIO_TRANSCODING_WORKERS"},
		{"audio cache budget too small", with("GATEWAY_AUDIO_CACHE_BUDGET", "1MiB"), "GATEWAY_AUDIO_CACHE_BUDGET"},
		{"audio cache budget shape", with("GATEWAY_AUDIO_CACHE_BUDGET", "1024"), "GATEWAY_AUDIO_CACHE_BUDGET"},
		{"audio cache dir empty", with("GATEWAY_AUDIO_CACHE_DIR", "  "), "GATEWAY_AUDIO_CACHE_DIR"},
		{"audio ffmpeg path empty", with("GATEWAY_FFMPEG_PATH", " "), "GATEWAY_FFMPEG_PATH"},
		{"media buffer enablement not boolean", map[string]string{"GATEWAY_MEDIA_BUFFER_ENABLED": "yes"}, "GATEWAY_MEDIA_BUFFER_ENABLED"},
		{"media buffer enablement empty", map[string]string{"GATEWAY_MEDIA_BUFFER_ENABLED": ""}, "GATEWAY_MEDIA_BUFFER_ENABLED"},
		{"media buffer enablement whitespace rejected", map[string]string{"GATEWAY_MEDIA_BUFFER_ENABLED": " true"}, "GATEWAY_MEDIA_BUFFER_ENABLED"},
		{"media buffer budget invalid", map[string]string{"GATEWAY_MEDIA_BUFFER_ENABLED": "true", "GATEWAY_MEDIA_BUFFER_BUDGET": "32767B"}, "GATEWAY_MEDIA_BUFFER_BUDGET"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := parseEnv(t, tc.env); err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("error = %v, want fatal naming %s", err, tc.key)
			}
		})
	}
}

func TestServiceEnvDiagnosticsNeverEchoConfiguredValues(t *testing.T) {
	// Invalid values may be operator-supplied junk or paste accidents
	// carrying secrets; warnings and fatal errors name keys and reasons,
	// never values.
	const secret = "hunter2-secret-ish"
	_, warnings, err := parseServiceEnv(lookupEnv(map[string]string{
		"GATEWAY_ADMIN_HISTORY_STREAM_DAYS": secret, "GATEWAY_AUDIO_TRANSCODING_ENABLED": "true",
		"GATEWAY_AUDIO_TRANSCODING_WORKERS": secret, "GATEWAY_MEDIA_BUFFER_ENABLED": secret,
		"GATEWAY_WEB_SUBTITLES_ENABLED": "true", "GATEWAY_SUBTITLE_CACHE_BUDGET": secret,
		"GATEWAY_MIN_RESUME_DURATION_SECONDS": secret,
	}))
	for _, warning := range warnings {
		if strings.Contains(warning, secret) {
			t.Fatalf("warning echoes the invalid value: %q", warning)
		}
	}
	if err != nil && strings.Contains(err.Error(), secret) {
		t.Fatalf("fatal error echoes the invalid value: %q", err)
	}
}

func TestServiceEnvReadsEachKeyOnce(t *testing.T) {
	counts := map[string]int{}
	if _, _, err := parseServiceEnv(func(key string) (string, bool) {
		counts[key]++
		return "", false
	}); err != nil {
		t.Fatal(err)
	}
	for key, n := range counts {
		if n != 1 {
			t.Fatalf("%s looked up %d times", key, n)
		}
	}
	for _, key := range []string{
		"GATEWAY_PUBLIC_URL", "GATEWAY_WEB_ASSETS_DIR", "GATEWAY_SERVER_ID",
		"GATEWAY_MEDIA_BUFFER_ENABLED", "GATEWAY_AUDIO_TRANSCODING_ENABLED", "GATEWAY_WEB_SUBTITLES_ENABLED",
		"GATEWAY_ADMIN_AUDIT_RETENTION_DAYS", "GATEWAY_MIN_RESUME_PCT", "GATEWAY_ADMIN_HISTORY_MINUTE_DAYS",
	} {
		if counts[key] != 1 {
			t.Fatalf("%s never parsed in the single pass: %v", key, counts)
		}
	}
}

func TestServiceEnvDerivationsKeepCompositionDefaults(t *testing.T) {
	audio, enabled := audioEnv{Enabled: true}.transcodeConfig("boot-1")
	if !enabled || audio.BootID != "boot-1" || audio.Workers != 0 || audio.CacheBytes != 0 || audio.FFmpegPath != "" {
		t.Fatalf("audio config = %+v enabled=%v", audio, enabled)
	}
	if want := filepath.Join(os.TempDir(), "emby-gateway-audio-cache"); audio.CacheDir != want {
		t.Fatalf("audio cache dir = %q want %q", audio.CacheDir, want)
	}
	if _, enabled := (audioEnv{}).transcodeConfig("boot-1"); enabled {
		t.Fatal("disabled audio module reported enabled")
	}

	captions, enabled := subtitleEnv{Enabled: true, CacheBytes: 32 << 20, Dir: "/subs"}.subtitleConfig("boot-1")
	if !enabled || captions.BootID != "boot-1" || captions.Workers != 1 || captions.CacheBytes != 32<<20 || captions.Dir != "/subs" ||
		captions.PrepareTimeout != 1500*time.Millisecond || captions.WorkTimeout != 30*time.Second {
		t.Fatalf("subtitle config = %+v enabled=%v", captions, enabled)
	}
	defaults, _ := subtitleEnv{Enabled: true}.subtitleConfig("boot-1")
	if defaults.CacheBytes != 128<<20 {
		t.Fatalf("subtitle cache default = %d", defaults.CacheBytes)
	}
	if want := filepath.Join(os.TempDir(), "emby-gateway-subtitles"); defaults.Dir != want {
		t.Fatalf("subtitle dir default = %q want %q", defaults.Dir, want)
	}
	if _, enabled := (subtitleEnv{}).subtitleConfig("boot-1"); enabled {
		t.Fatal("disabled subtitle module reported enabled")
	}
}
