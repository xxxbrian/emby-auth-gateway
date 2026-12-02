package gateway

import (
	"crypto/sha256"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// loginFailureLimiter reserves all three budgets together. Admission at capacity
// retains existing budgets until they expire or their reservations are released.
type loginFailureLimiter struct {
	mu         sync.Mutex
	entries    map[loginBudget]*loginFailureEntry
	maxEntries int
	nextSweep  time.Time
	now        func() time.Time
}

type loginBudget struct {
	username [sha256.Size]byte
	clientIP netip.Addr
	limit    int
}

type loginReservation struct {
	limiter *loginFailureLimiter
	budgets [3]loginBudget
}

type loginFailureEntry struct {
	count         int
	inFlight      int
	expiresAt     time.Time
	blockedTill   time.Time
	blockDuration time.Duration
}

func (e *loginFailureEntry) expire(now time.Time) {
	if !now.Before(e.expiresAt) {
		*e = loginFailureEntry{inFlight: e.inFlight}
	}
}

func newLoginFailureLimiter(now func() time.Time) *loginFailureLimiter {
	return &loginFailureLimiter{entries: map[loginBudget]*loginFailureEntry{}, maxEntries: loginFailureMaxEntries, now: now}
}

func (l *loginFailureLimiter) reserve(username, clientIP string) *loginReservation {
	pair := loginFailureKey(username, clientIP)
	budgets := [3]loginBudget{
		pair,
		{username: pair.username, limit: loginFailureUserLimit},
		{clientIP: pair.clientIP, limit: loginFailureIPLimit},
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	swept := !now.Before(l.nextSweep)
	if swept {
		l.sweepLocked(now)
	}
	entryCount := len(l.entries)
	for _, budget := range budgets {
		entry := l.entries[budget]
		if entry == nil {
			entryCount++
			continue
		}
		entry.expire(now)
		if now.Before(entry.blockedTill) || entry.count+entry.inFlight >= budget.limit {
			return nil
		}
	}
	if entryCount > l.maxEntries && !swept {
		l.sweepLocked(now)
		entryCount = len(l.entries)
		for _, budget := range budgets {
			if l.entries[budget] == nil {
				entryCount++
			}
		}
	}
	if entryCount > l.maxEntries {
		return nil
	}
	for _, budget := range budgets {
		entry := l.entries[budget]
		if entry == nil {
			entry = &loginFailureEntry{}
			l.entries[budget] = entry
		}
		entry.inFlight++
	}
	return &loginReservation{limiter: l, budgets: budgets}
}

// settle releases a handler-owned reservation once, including on early exits.
func (r *loginReservation) settle(failed bool) {
	l := r.limiter
	if l == nil {
		return
	}
	r.limiter = nil
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	for _, budget := range r.budgets {
		entry := l.entries[budget]
		if entry == nil {
			continue
		}
		entry.expire(now)
		entry.inFlight--
		if failed {
			if entry.count == 0 {
				entry.expiresAt = now.Add(loginFailureWindow)
			}
			entry.count++
			if entry.count == budget.limit {
				entry.count = 0
				entry.blockDuration = min(max(2*entry.blockDuration, loginFailureBlockDuration), loginFailureMaxBlockDuration)
				entry.blockedTill = now.Add(entry.blockDuration)
				entry.expiresAt = entry.blockedTill.Add(loginFailureWindow)
			}
		}
		if entry.inFlight == 0 && entry.expiresAt.IsZero() {
			delete(l.entries, budget)
		}
	}
}

// sweepLocked drops expired entries with no outstanding reservations.
func (l *loginFailureLimiter) sweepLocked(now time.Time) {
	l.nextSweep = now.Add(loginFailureSweepInterval)
	for key, entry := range l.entries {
		if entry.inFlight == 0 && !now.Before(entry.expiresAt) {
			delete(l.entries, key)
		}
	}
}

func loginFailureKey(username, clientIP string) loginBudget {
	addr, err := netip.ParseAddr(clientIP)
	if err != nil {
		addr = netip.IPv4Unspecified()
	}
	addr = addr.Unmap()
	if addr.Is6() {
		addr = netip.PrefixFrom(addr, 64).Masked().Addr()
	}
	return loginBudget{username: sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(username)))), clientIP: addr, limit: loginFailureLimit}
}
