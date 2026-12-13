package gateway

import (
	"context"
	"sync"
)

type upgradeLease struct {
	cancel context.CancelFunc
}

type upgradeLeases map[*upgradeLease]struct{}

func (leases upgradeLeases) cancelAll() {
	for lease := range leases {
		lease.cancel()
	}
}

type upgradeRegistry struct {
	mu        sync.Mutex
	closed    bool
	bySession map[string]upgradeLeases
}

// Register before reading the session so a concurrent revocation also cancels
// a handshake that is still authenticating against the old session record.
func (r *upgradeRegistry) register(parent context.Context, hash string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	lease := &upgradeLease{cancel: cancel}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		cancel()
		return ctx, cancel
	}
	if r.bySession == nil {
		r.bySession = make(map[string]upgradeLeases)
	}
	if r.bySession[hash] == nil {
		r.bySession[hash] = make(upgradeLeases)
	}
	r.bySession[hash][lease] = struct{}{}
	r.mu.Unlock()

	return ctx, func() {
		cancel()
		r.mu.Lock()
		defer r.mu.Unlock()
		leases := r.bySession[hash]
		delete(leases, lease)
		if len(leases) == 0 {
			delete(r.bySession, hash)
		}
	}
}

func (r *upgradeRegistry) closeAll() {
	r.mu.Lock()
	r.closed = true
	sessions := r.bySession
	r.bySession = nil
	r.mu.Unlock()
	for _, leases := range sessions {
		leases.cancelAll()
	}
}

func (r *upgradeRegistry) endSession(hash string) {
	r.mu.Lock()
	leases := r.bySession[hash]
	delete(r.bySession, hash)
	r.mu.Unlock()
	leases.cancelAll()
}

// EndSession releases local resources owned by one revoked or deleted session.
func (s *Server) EndSession(tokenHash string) {
	if tokenHash == "" {
		return
	}
	s.upgrades.endSession(tokenHash)
	if s.cfg.Transcoder != nil {
		s.cfg.Transcoder.EndOwner(tokenHash)
	}
}
