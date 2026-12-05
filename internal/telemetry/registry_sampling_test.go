package telemetry

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Concurrent cold and stale callers must share one heap refresh instead of each
// running ReadMemStats, and the gauge must stay populated.
func TestHeapSampleSerializesConcurrentRefresh(t *testing.T) {
	for _, stale := range []bool{false, true} {
		r := New(nil)
		base := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
		var calls atomic.Int32
		r.heapSample = func() uint64 { calls.Add(1); return 8192 }
		r.now = func() time.Time { return base }
		if stale {
			r.heapSampledAt = base.Add(-time.Hour)
		}
		start, wg := make(chan struct{}), sync.WaitGroup{}
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if got := r.heapBytes(base); got != 8192 {
					t.Errorf("heap=%d want 8192", got)
				}
			}()
		}
		close(start)
		wg.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("stale=%v samples=%d want 1 shared refresh", stale, got)
		}
		if got := r.LiveSnapshot().Runtime.HeapBytes; got != 8192 {
			t.Fatalf("gauge heap_bytes=%d want 8192", got)
		}
	}
}
