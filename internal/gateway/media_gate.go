package gateway

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// ErrActiveMedia reports a busy media gate or an expired force wait.
var ErrActiveMedia = errors.New("active media copies in progress")

const defaultReconfigureWait = 30 * time.Second

type mediaCopyGate struct {
	generation atomic.Uint64
	mu         sync.Mutex
	copies     map[context.Context]context.CancelFunc
	drained    chan struct{}
	exclusive  chan struct{}
}

// ActiveMediaCopies returns the number of admitted copies still in progress or cleanup.
func (s *Server) ActiveMediaCopies() int {
	if s == nil {
		return 0
	}
	s.mediaGate.mu.Lock()
	defer s.mediaGate.mu.Unlock()
	return len(s.mediaGate.copies)
}

// begin checks the generation captured before upstream selection or source open.
// The caller must release the registration after all copy cleanup.
func (g *mediaCopyGate) begin(ctx context.Context, generation uint64) (context.Context, func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.exclusive != nil || generation != g.generation.Load() || ctx.Err() != nil {
		return nil, nil
	}

	copyCtx, cancel := context.WithCancel(ctx)
	if g.copies == nil {
		g.copies = make(map[context.Context]context.CancelFunc)
	}
	g.copies[copyCtx] = cancel
	return copyCtx, func() {
		cancel()
		g.mu.Lock()
		defer g.mu.Unlock()
		delete(g.copies, copyCtx)
		if len(g.copies) == 0 && g.drained != nil {
			close(g.drained)
			g.drained = nil
		}
	}
}

// TryAcquireReconfigure reserves the gate for an upstream swap. Force cancels
// admitted copies, then waits for their cleanup within the request and time bounds.
// The first release advances the generation if the upstream was swapped.
func (s *Server) TryAcquireReconfigure(ctx context.Context, force bool) (release func(swapped bool), err error) {
	if s == nil {
		return func(bool) {}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !force {
		return s.mediaGate.acquire(ctx, false)
	}
	wait, cancel := context.WithTimeout(ctx, defaultReconfigureWait)
	defer cancel()
	release, err = s.mediaGate.acquire(wait, true)
	if err == context.DeadlineExceeded && ctx.Err() == nil {
		return nil, ErrActiveMedia
	}
	return release, err
}

func (g *mediaCopyGate) acquire(ctx context.Context, force bool) (func(bool), error) {
	g.mu.Lock()
	for force && g.exclusive != nil {
		released := g.exclusive
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-released:
		}
		g.mu.Lock()
	}
	if err := ctx.Err(); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	if g.exclusive != nil || (!force && len(g.copies) != 0) {
		g.mu.Unlock()
		return nil, ErrActiveMedia
	}

	g.exclusive = make(chan struct{})
	cancels := make([]context.CancelFunc, 0, len(g.copies))
	for _, cancel := range g.copies {
		cancels = append(cancels, cancel)
	}
	if len(cancels) != 0 && g.drained == nil {
		g.drained = make(chan struct{})
	}
	drained := g.drained
	g.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	if drained != nil {
		select {
		case <-ctx.Done():
		case <-drained:
		}
	}
	if err := ctx.Err(); err != nil {
		g.release(false)
		return nil, err
	}
	var once sync.Once
	return func(swapped bool) {
		once.Do(func() { g.release(swapped) })
	}, nil
}

func (g *mediaCopyGate) release(swapped bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if swapped {
		g.generation.Add(1)
	}
	close(g.exclusive)
	g.exclusive = nil
}
