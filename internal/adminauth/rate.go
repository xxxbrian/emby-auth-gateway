package adminauth

import (
	"net/netip"
	"sync"
	"time"
)

const maxRateWindows = 10_000

// RateLimiter is a simple fixed-window counter limiter.
type RateLimiter struct {
	mu          sync.Mutex
	windows     map[string]*rateWindow
	nextCleanup time.Time

	limit  int
	window time.Duration
	now    func() time.Time
}

type rateWindow struct {
	count int
	start time.Time
}

// NewRateLimiter creates a limiter allowing limit events per window.
func NewRateLimiter(limit int, window time.Duration) *RateLimiter {
	if limit <= 0 {
		limit = 20
	}
	if window <= 0 {
		window = time.Minute
	}
	return &RateLimiter{
		windows: make(map[string]*rateWindow),
		limit:   limit,
		window:  window,
		now:     time.Now,
	}
}

// IPRateKey groups IPv6 clients by /64 and IPv4 clients by address.
func IPRateKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return "ip:unknown"
	}
	addr = addr.Unmap()
	if addr.Is6() {
		return "ip:" + netip.PrefixFrom(addr, 64).Masked().String()
	}
	return "ip:" + addr.String()
}

// Allow reports whether key may proceed and records the attempt when allowed.
func (r *RateLimiter) Allow(key string) bool {
	if r == nil {
		return true
	}
	if key == "" {
		key = "_"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()

	if len(r.windows) >= maxRateWindows && !now.Before(r.nextCleanup) {
		r.nextCleanup = now.Add(min(r.window, time.Second))
		for key, window := range r.windows {
			if now.Sub(window.start) >= r.window {
				delete(r.windows, key)
			}
		}
	}

	w := r.windows[key]
	if w == nil && len(r.windows) >= maxRateWindows {
		return false
	}
	if w == nil || now.Sub(w.start) >= r.window {
		r.windows[key] = &rateWindow{count: 1, start: now}
		return true
	}
	if w.count >= r.limit {
		return false
	}
	w.count++
	return true
}
