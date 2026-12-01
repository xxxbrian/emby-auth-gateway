package main

import (
	"testing"
	"time"
)

func TestHistoryRetentionFromEnv(t *testing.T) {
	env := map[string]string{
		"GATEWAY_ADMIN_HISTORY_MINUTE_DAYS":   "7",
		"GATEWAY_ADMIN_HISTORY_HOUR_DAYS":     "0",
		"GATEWAY_ADMIN_HISTORY_PLAYBACK_DAYS": "-3",
		"GATEWAY_ADMIN_HISTORY_STREAM_DAYS":   "junk",
	}
	ret := historyRetentionFromEnv(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	day := 24 * time.Hour
	if ret.Minute != 7*day || ret.Hour != 0 || ret.Playback != 0 || ret.Stream != 90*day {
		t.Fatalf("retention = %+v", ret)
	}
	def := historyRetentionFromEnv(func(string) (string, bool) { return "", false })
	if def.Minute != 30*day || def.Hour != 0 || def.Playback != 0 || def.Stream != 90*day {
		t.Fatalf("default retention = %+v", def)
	}
}
