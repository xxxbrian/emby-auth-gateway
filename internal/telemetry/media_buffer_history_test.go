package telemetry

import (
	"testing"
	"time"
	"unsafe"
)

// gaugeSlotAt returns the committed slot for the bucket containing t, or the
// zero slot when the bucket has no committed cycle.
func gaugeSlotAt(ring *mediaBufferGaugeRing, t time.Time) mediaBufferGaugeSlot {
	u := ring.unit(t)
	slot := ring.slots[int(u%int64(len(ring.slots)))]
	if !slot.present || slot.unit != u {
		return mediaBufferGaugeSlot{}
	}
	return slot
}

func TestMediaBufferMinutePeaksPreserveShortFaultAndCoherentSnapshot(t *testing.T) {
	base := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	ring := newMediaBufferGaugeRing(time.Minute, 3)
	fault := MediaBufferAggregate{Health: MediaBufferHealthWarning, HardBudgetBytes: 100, AllocatedBytes: 80, OwnedBytes: 50, FreeBytes: 30, UnallocatedOptionalBytes: 20, ActiveRequests: 8, QueuedBytes: 64, PoolContentionCount: 1, UpstreamStallCount: 2, WarningStreams: 2}
	healthy := MediaBufferAggregate{Health: MediaBufferHealthHealthy, HardBudgetBytes: 100, AllocatedBytes: 40, OwnedBytes: 10, FreeBytes: 30, UnallocatedOptionalBytes: 60, ActiveRequests: 2, QueuedBytes: 8}
	ring.put(base.Add(5*time.Second), fault)
	ring.put(base.Add(55*time.Second), healthy)
	ring.put(base.Add(2*time.Minute), healthy)
	first := gaugeSlotAt(ring, base)
	if first.aggregate.OwnedBytes != 10 || first.aggregate.AllocatedBytes != 40 || first.aggregate.Health != MediaBufferHealthHealthy {
		t.Fatalf("last coherent snapshot changed: %+v", first.aggregate)
	}
	if first.peaks.Health != MediaBufferHealthWarning || first.peaks.PoolContentionCount != 1 || first.peaks.UpstreamStallCount != 2 || first.peaks.OwnedBytes != 50 {
		t.Fatalf("lost short fault: %+v", first.peaks)
	}
	if gap := gaugeSlotAt(ring, base.Add(time.Minute)); gap.present {
		t.Fatalf("gap synthesized: %+v", gap)
	}
	if third := gaugeSlotAt(ring, base.Add(2*time.Minute)); third.peaks.Health != MediaBufferHealthHealthy || third.peaks.PoolContentionCount != 0 {
		t.Fatalf("carried peaks into next bucket: %+v", third.peaks)
	}
	ring.put(base.Add(3*time.Minute), healthy)
	if wrapped := gaugeSlotAt(ring, base.Add(3*time.Minute)); wrapped.peaks.Health != MediaBufferHealthHealthy {
		t.Fatalf("wrapped peaks retained: %+v", wrapped.peaks)
	}
	if old := gaugeSlotAt(ring, base); old.present {
		t.Fatalf("overwritten bucket still readable: %+v", old)
	}
}

func TestMediaBufferCompletionQueueSequencesAndDetectsGaps(t *testing.T) {
	q := newMediaBufferCompletionQueue(4)
	backing := unsafe.SliceData(q.slots)
	push := func(n int) {
		for i := 0; i < n; i++ {
			q.push(MediaBufferCompletionDTO{StreamID: idString(q.next + 1)})
		}
	}
	push(3)
	items, last, gap := q.after(0, 2)
	if len(items) != 2 || items[0].StreamID != "1" || items[1].StreamID != "2" || last != 2 || gap {
		t.Fatalf("first read=%+v last=%d gap=%v", items, last, gap)
	}
	items, last, gap = q.after(last, 10)
	if len(items) != 1 || items[0].StreamID != "3" || last != 3 || gap {
		t.Fatalf("second read=%+v last=%d gap=%v", items, last, gap)
	}
	if items, again, gap := q.after(last, 10); len(items) != 0 || again != last || gap {
		t.Fatalf("drained read=%+v last=%d gap=%v", items, again, gap)
	}

	// Six more overwrite 1..5; the reader at 3 lost 4 and 5.
	push(6)
	items, last, gap = q.after(3, 10)
	if !gap || len(items) != 4 || items[0].StreamID != "6" || items[3].StreamID != "9" || last != 9 {
		t.Fatalf("overwritten read=%+v last=%d gap=%v", items, last, gap)
	}
	if q.count != 4 || len(q.slots) != 4 || cap(q.slots) != 4 || unsafe.SliceData(q.slots) != backing {
		t.Fatalf("queue grew or reallocated: count=%d len=%d cap=%d", q.count, len(q.slots), cap(q.slots))
	}
}
