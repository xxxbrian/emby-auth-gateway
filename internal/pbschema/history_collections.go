package pbschema

import "github.com/pocketbase/pocketbase/core"

// Durable admin history added in 0.12.6. These collections carry no relations
// so they can be created on top of the frozen v060 schema in one step and stay
// readable in the PocketBase dashboard even after a user record is removed.
var historyNames = []string{"metric_rollups", "playback_sessions", "media_streams"}

func historyCollections() []*core.Collection {
	return []*core.Collection{metricRollups(), playbackSessions(), mediaStreams()}
}

func ints(c *core.Collection, names ...string) {
	for _, name := range names {
		c.Fields.Add(&core.NumberField{Name: name, OnlyInt: true})
	}
}

func texts(c *core.Collection, max int, names ...string) {
	for _, name := range names {
		c.Fields.Add(&core.TextField{Name: name, Max: max})
	}
}

// metricRollups stores one row per closed minute ("1m") and per closed hour
// ("1h"). Counters are sums over the bucket, *_peak fields are maxima, and
// samples counts the covered minutes so rates stay correct across restarts.
func metricRollups() *core.Collection {
	c := base("metric_rollups")
	c.Fields.Add(&core.SelectField{Name: "resolution", Required: true, MaxSelect: 1, Values: []string{"1m", "1h"}})
	c.Fields.Add(&core.DateField{Name: "bucket", Required: true})
	c.Fields.Add(&core.TextField{Name: "boot_id", Max: 64})
	ints(c, "samples", "requests", "errors", "rejects", "userdata_fails", "overlay_fails", "bytes_in", "bytes_out")
	c.Fields.Add(&core.NumberField{Name: "mbps_in_peak"})
	c.Fields.Add(&core.NumberField{Name: "mbps_out_peak"})
	ints(c, "upstream_requests", "upstream_errors", "upstream_latency_sum_ms", "upstream_latency_max_ms",
		"playbacks_peak", "sessions_peak", "transfers_peak", "transcodes_peak",
		"buffer_budget_bytes", "buffer_owned_peak_bytes", "buffer_active_peak", "buffer_warning_peak", "buffer_critical_peak",
		"buffer_upstream_stall_peak", "buffer_downstream_stall_peak", "buffer_contention_peak", "buffer_starvation_peak")
	c.Fields.Add(&core.TextField{Name: "buffer_health", Max: 16})
	c.AddIndex("idx_metric_rollups_bucket", true, "resolution, bucket", "")
	return c
}

// playbackSessions is one row per observed playback (first report to last
// report). end_reason is empty while the playback is still active.
func playbackSessions() *core.Collection {
	c := base("playback_sessions")
	c.Fields.Add(&core.TextField{Name: "key", Required: true, Max: 128})
	texts(c, 80, "user_id")
	texts(c, 255, "username", "device")
	c.Fields.Add(&core.TextField{Name: "item_id", Required: true, Max: 80})
	texts(c, 500, "item_name")
	texts(c, 64, "source_ref", "boot_id")
	texts(c, 32, "play_method")
	c.Fields.Add(&core.BoolField{Name: "audio_conversion"})
	c.Fields.Add(&core.DateField{Name: "started_at", Required: true})
	c.Fields.Add(&core.DateField{Name: "last_seen_at", Required: true})
	c.Fields.Add(&core.DateField{Name: "ended_at"})
	c.Fields.Add(&core.SelectField{Name: "end_reason", MaxSelect: 1, Values: []string{"ended", "interrupted"}})
	ints(c, "start_position_ticks", "position_ticks", "runtime_ticks", "bytes_out")
	c.Fields.Add(&core.BoolField{Name: "paused"})
	c.AddIndex("idx_playback_sessions_key", true, "key", "")
	c.AddIndex("idx_playback_sessions_started", false, "started_at", "")
	c.AddIndex("idx_playback_sessions_user", false, "user_id, started_at", "")
	c.AddIndex("idx_playback_sessions_item", false, "item_id", "")
	return c
}

// mediaStreams stores completed buffered media streams (one HTTP media body).
func mediaStreams() *core.Collection {
	c := base("media_streams")
	c.Fields.Add(&core.TextField{Name: "boot_id", Required: true, Max: 64})
	c.Fields.Add(&core.TextField{Name: "stream_id", Required: true, Max: 32})
	texts(c, 80, "user_id")
	texts(c, 255, "username", "device")
	texts(c, 80, "item_id")
	texts(c, 64, "source_ref")
	texts(c, 16, "media_mode")
	texts(c, 40, "outcome")
	c.Fields.Add(&core.DateField{Name: "started_at"})
	c.Fields.Add(&core.DateField{Name: "completed_at", Required: true})
	ints(c, "duration_ms", "bytes_read", "bytes_written", "peak_owned_bytes", "peak_debt_bytes", "peak_queued_bytes", "peak_writing_bytes")
	c.Fields.Add(&core.JSONField{Name: "waits", MaxSize: 4096})
	c.Fields.Add(&core.BoolField{Name: "invariant_observed"})
	c.AddIndex("idx_media_streams_identity", true, "boot_id, stream_id", "")
	c.AddIndex("idx_media_streams_completed", false, "completed_at", "")
	c.AddIndex("idx_media_streams_user", false, "user_id, completed_at", "")
	c.AddIndex("idx_media_streams_item", false, "item_id", "")
	return c
}
