package gateway

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrActiveMedia is returned by TryAcquireReconfigure when media body copies
// hold the shared media gate: immediately when force=false, and after the
// bounded force wait when force=true.
var ErrActiveMedia = errors.New("active media copies in progress")

// ActiveMediaCopies returns the number of in-flight media body copies.
// Never reports negative (defensive clamp if the counter is ever corrupted).
func (s *Server) ActiveMediaCopies() int {
	if s == nil {
		return 0
	}
	n := s.mediaInflight.Load()
	if n < 0 {
		return 0
	}
	return int(n)
}

// beginMediaCopy acquires a shared hold on the media gate and increments the
// inflight counter. Pair with endMediaCopy (typically via defer).
func (s *Server) beginMediaCopy() {
	if s == nil {
		return
	}
	s.mediaGate.RLock()
	s.mediaInflight.Add(1)
}

// endMediaCopy releases a shared media-gate hold and decrements the inflight counter.
func (s *Server) endMediaCopy() {
	if s == nil {
		return
	}
	s.mediaInflight.Add(-1)
	s.mediaGate.RUnlock()
}

// Default bounds for a forced reconfigure waiting on in-flight media copies.
const (
	defaultReconfigureWait = 30 * time.Second
	defaultReconfigurePoll = 25 * time.Millisecond
)

// tryBeginReconfigure acquires the exclusive media gate for upstream reconfigure.
// When force is false, it fails immediately with ErrActiveMedia if any copy is
// in progress. When force is true, it retries TryLock until the copies drain,
// the request context ends (ctx.Err()) or reconfigureWait passes (ErrActiveMedia).
// It never blocks in Lock: a pending RWMutex writer would stall every new
// RLock, so new playback would hang behind the longest in-flight stream.
// The returned release function must be called to unlock (safe to call more than once).
func (s *Server) tryBeginReconfigure(ctx context.Context, force bool) (release func(), err error) {
	if s == nil {
		return func() {}, nil
	}
	if !s.mediaGate.TryLock() {
		if !force {
			return nil, ErrActiveMedia
		}
		if err := s.waitReconfigureGate(ctx); err != nil {
			return nil, err
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() { s.mediaGate.Unlock() })
	}, nil
}

func (s *Server) waitReconfigureGate(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	wait, poll := s.reconfigureWait, s.reconfigurePoll
	if wait <= 0 {
		wait = defaultReconfigureWait
	}
	if poll <= 0 {
		poll = defaultReconfigurePoll
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("%w: copies still running after %s", ErrActiveMedia, wait)
		case <-ticker.C:
			if s.mediaGate.TryLock() {
				return nil
			}
		}
	}
}

// TryAcquireReconfigure is the admin-facing exclusive reconfigure gate.
// See tryBeginReconfigure.
func (s *Server) TryAcquireReconfigure(ctx context.Context, force bool) (release func(), err error) {
	return s.tryBeginReconfigure(ctx, force)
}
