package gateway

import (
	"sync/atomic"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

// Test-only views of the media-buffer live state. Production code records the
// same transitions through the *PreTerminal methods from the copy loop and the
// buffer controller, and freezes them by calling markTerminalAt.

// newFakeMediaBufferClock drives a live state from a fixed origin so wait and
// age assertions do not depend on wall-clock time.
func newFakeMediaBufferClock(origin time.Time, initialMS int64) *mediaBufferClock {
	value := &atomic.Int64{}
	value.Store(initialMS)
	return &mediaBufferClock{origin: origin.UTC(), fakeMS: value}
}

func (c *mediaBufferClock) advance(delta time.Duration) {
	if c != nil && c.fakeMS != nil {
		c.fakeMS.Add(delta.Milliseconds())
	}
}

func (s *mediaBufferLiveState) completedAt() time.Time {
	if s == nil || s.clock == nil {
		return time.Time{}
	}
	return s.completedAtMS(s.clock.nowMS())
}

// Test-only guarded setter: production publishes through the PreTerminal
// variants from the copy loop, which already knows the state is live.
func (s *mediaBufferLiveState) projectAllocation(target, owned, debt int64) {
	if s != nil && !s.terminal.Load() {
		s.projectAllocationPreTerminal(target, owned, debt)
	}
}

func (s *mediaBufferLiveState) projectBlocker(blocker telemetry.MediaBufferAllocationBlocker) {
	if s != nil && !s.terminal.Load() {
		s.projectBlockerPreTerminal(blocker)
	}
}

func (s *mediaBufferLiveState) setQueued(bytes int64) {
	if s != nil && !s.terminal.Load() {
		s.setQueuedPreTerminal(bytes)
	}
}

func (s *mediaBufferLiveState) setWriting(bytes int64) {
	if s != nil && !s.terminal.Load() {
		s.setWritingPreTerminal(bytes)
	}
}

func (s *mediaBufferLiveState) markTerminal() {
	if s != nil {
		s.markTerminalAt(s.clock.nowMS())
	}
}

// requestSnapshot is the test-only read of a request's controller state.
func (r *mediaBufferRequest) snapshot() mediaBufferRequestSnapshot {
	b := r.buffer
	b.mu.Lock()
	defer b.mu.Unlock()
	return mediaBufferRequestSnapshot{
		ID:         r.id,
		Target:     r.target,
		Owned:      r.owned,
		Debt:       r.debt,
		Requesting: r.waiting || r.pending != nil,
		Pending:    r.pending != nil,
		Closed:     r.closed,
	}
}

// close releases the request without live observation; production always
// closes through closeAndCaptureTerminal with the attached live state.
func (r *mediaBufferRequest) close() error {
	_, _, err := r.closeAndCaptureTerminal(nil)
	return err
}

type mediaBufferRequestSnapshot struct {
	ID         uint64
	Target     int64
	Owned      int64
	Debt       int64
	Requesting bool
	Pending    bool
	Closed     bool
}
