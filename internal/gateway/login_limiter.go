package gateway

import (
	"strings"
	"sync"
	"time"
)

// loginFailureLimiter counts failed logins per (username, client IP) key.
// Failures count within loginFailureWindow from the first one; reaching
// loginFailureLimit blocks the key for loginFailureBlockDuration. The map is
// bounded: expired entries are swept periodically, and at maxEntries one
// entry is evicted (see evictLocked) before a new key is tracked.
type loginFailureLimiter struct {
	mu         sync.Mutex
	entries    map[string]loginFailureEntry
	maxEntries int
	nextSweep  time.Time
}

type loginFailureEntry struct {
	count       int
	windowStart time.Time
	blockedTill time.Time
}

// expiresAt is when the entry stops affecting decisions and may be dropped.
func (e loginFailureEntry) expiresAt() time.Time {
	if !e.blockedTill.IsZero() {
		return e.blockedTill
	}
	return e.windowStart.Add(loginFailureWindow)
}

func newLoginFailureLimiter() *loginFailureLimiter {
	return &loginFailureLimiter{entries: map[string]loginFailureEntry{}, maxEntries: loginFailureMaxEntries}
}

func (l *loginFailureLimiter) blocked(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry, ok := l.entries[key]
	if !ok || entry.blockedTill.IsZero() {
		return false
	}
	if now.Before(entry.blockedTill) {
		return true
	}
	delete(l.entries, key)
	return false
}

func (l *loginFailureLimiter) recordFailure(key string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweepLocked(now)
	entry, ok := l.entries[key]
	if ok && !now.Before(entry.expiresAt()) {
		ok = false
	}
	if !ok {
		if _, present := l.entries[key]; !present && len(l.entries) >= l.maxEntries {
			l.evictLocked()
		}
		entry = loginFailureEntry{windowStart: now}
	}
	entry.count++
	if entry.count >= loginFailureLimit {
		entry.blockedTill = now.Add(loginFailureBlockDuration)
	}
	l.entries[key] = entry
}

// sweepLocked drops expired entries once per sweep interval, or immediately
// when the map is full.
func (l *loginFailureLimiter) sweepLocked(now time.Time) {
	if now.Before(l.nextSweep) && len(l.entries) < l.maxEntries {
		return
	}
	l.nextSweep = now.Add(loginFailureSweepInterval)
	for key, entry := range l.entries {
		if !now.Before(entry.expiresAt()) {
			delete(l.entries, key)
		}
	}
}

// evictLocked makes room for a new key. It drops the oldest counting entry
// and keeps active blocks, so flooding new keys cannot lift a block; only
// when every entry is blocked does the block ending soonest go.
func (l *loginFailureLimiter) evictLocked() {
	var victim string
	var victimBlocked bool
	var victimAt time.Time
	for key, entry := range l.entries {
		isBlocked := !entry.blockedTill.IsZero()
		at := entry.windowStart
		if isBlocked {
			at = entry.blockedTill
		}
		if victim == "" || (victimBlocked && !isBlocked) || (victimBlocked == isBlocked && at.Before(victimAt)) {
			victim, victimBlocked, victimAt = key, isBlocked, at
		}
	}
	delete(l.entries, victim)
}

func (l *loginFailureLimiter) clear(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, key)
}

func loginFailureKey(username, clientIP string) string {
	return strings.ToLower(strings.TrimSpace(username)) + "\x00" + clientIP
}
