package transcode

import (
	"maps"
	"testing"
	"time"
)

// observe() published a frame without process metrics and then a patched copy,
// so a reader between the two Stores saw null RSS/CPU. The frame must be built
// once, with the metrics in it.
func TestPublishObservationIncludesMetricsOnce(t *testing.T) {
	m := &Manager{jobs: map[string]*job{"job-1": {id: "job-1", created: time.Now().UTC(), state: "producing", identity: Identity{ItemID: "item"}}}, cache: &catalog{entries: map[string]*artifact{}}}
	rss, cpu := int64(2048), 12.5
	m.publishObservationWithMetrics(map[string]processMetrics{"job-1": {RSS: &rss, CPU: &cpu}})
	published := m.Snapshot()
	got := published.Jobs[0]
	if len(published.Jobs) != 1 || got.RSSBytes == nil || *got.RSSBytes != 2048 || got.CPUPercent == nil || *got.CPUPercent != 12.5 {
		t.Fatalf("metrics rss=%v cpu=%v", got.RSSBytes, got.CPUPercent)
	}
	// Publishing again must not mutate the frame a reader already holds.
	m.publishObservationWithMetrics(nil)
	if m.Snapshot().Jobs[0].RSSBytes != nil || published.Jobs[0].RSSBytes == nil {
		t.Fatal("republish mutated an already published frame")
	}
}

// Observation used to copy up to 16384 cache keys under m.mu, blocking Open,
// serveInput and worker callbacks. Grouping belongs to the catalog.
func TestCacheSizesByJob(t *testing.T) {
	c := &catalog{entries: map[string]*artifact{
		"job-a/0": {size: 100}, "job-a/1": {size: 200},
		"retired/0": {size: 999, retired: true}, "noindex": {size: 1},
	}}
	// Retired artifacts and keys without an index segment are skipped.
	if got, want := c.sizesByJob(), map[string]map[string]int64{"job-a": {"0": 100, "1": 200}}; !maps.EqualFunc(got, want, maps.Equal) {
		t.Fatalf("grouped=%v want %v", got, want)
	}
}
