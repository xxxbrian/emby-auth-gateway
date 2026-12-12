package gateway

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

func TestClientIPFromMirrorsPocketBaseRealIP(t *testing.T) {
	both := []string{"CF-Connecting-IP", "X-Forwarded-For"}
	cases := []struct {
		name    string
		trusted TrustedProxy
		remote  string
		headers map[string][]string
		want    string
	}{
		{name: "no trust ignores spoofed XFF", remote: "203.0.113.9:5555", headers: map[string][]string{"X-Forwarded-For": {"1.2.3.4"}}, want: "203.0.113.9"},
		{name: "no trust ignores CF header", remote: "203.0.113.9:5555", headers: map[string][]string{"CF-Connecting-IP": {"1.2.3.4"}}, want: "203.0.113.9"},
		{name: "untrusted header ignored", trusted: TrustedProxy{Headers: []string{"CF-Connecting-IP"}}, remote: "203.0.113.9:5555", headers: map[string][]string{"X-Forwarded-For": {"1.2.3.4"}}, want: "203.0.113.9"},
		{name: "CF-Connecting-IP trusted", trusted: TrustedProxy{Headers: both, UseLeftmostIP: true}, remote: "10.0.0.2:443", headers: map[string][]string{"CF-Connecting-IP": {"198.51.100.7"}, "X-Forwarded-For": {"1.2.3.4, 198.51.100.7"}}, want: "198.51.100.7"},
		{name: "falls through to next trusted header", trusted: TrustedProxy{Headers: both, UseLeftmostIP: true}, remote: "10.0.0.2:443", headers: map[string][]string{"X-Forwarded-For": {"198.51.100.8, 10.0.0.1"}}, want: "198.51.100.8"},
		{name: "leftmost skips invalid entries", trusted: TrustedProxy{Headers: []string{"X-Forwarded-For"}, UseLeftmostIP: true}, remote: "10.0.0.2:443", headers: map[string][]string{"X-Forwarded-For": {"unknown, 198.51.100.1, 198.51.100.2"}}, want: "198.51.100.1"},
		{name: "rightmost by default", trusted: TrustedProxy{Headers: []string{"X-Forwarded-For"}}, remote: "10.0.0.2:443", headers: map[string][]string{"X-Forwarded-For": {"1.2.3.4, 198.51.100.1, garbage"}}, want: "198.51.100.1"},
		{name: "last header value wins", trusted: TrustedProxy{Headers: []string{"X-Forwarded-For"}, UseLeftmostIP: true}, remote: "10.0.0.2:443", headers: map[string][]string{"X-Forwarded-For": {"1.2.3.4", "198.51.100.3"}}, want: "198.51.100.3"},
		{name: "no valid IP falls back to RemoteAddr", trusted: TrustedProxy{Headers: []string{"X-Forwarded-For"}}, remote: "10.0.0.2:443", headers: map[string][]string{"X-Forwarded-For": {"garbage"}}, want: "10.0.0.2"},
		{name: "IPv6 expanded like PocketBase", trusted: TrustedProxy{Headers: []string{"CF-Connecting-IP"}}, remote: "10.0.0.2:443", headers: map[string][]string{"CF-Connecting-IP": {"2001:db8::1"}}, want: "2001:0db8:0000:0000:0000:0000:0000:0001"},
		{name: "IPv6 RemoteAddr", remote: "[2001:db8::2]:443", want: "2001:0db8:0000:0000:0000:0000:0000:0002"},
		{name: "unparseable RemoteAddr kept", remote: "pipe", want: "pipe"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/emby/System/Info", nil)
			r.RemoteAddr = tc.remote
			for name, values := range tc.headers {
				for _, value := range values {
					r.Header.Add(name, value)
				}
			}
			if got := clientIPFrom(r, tc.trusted); got != tc.want {
				t.Fatalf("clientIPFrom = %q, want %q", got, tc.want)
			}
		})
	}
}

func failLogin(t *testing.T, server *Server, configure func(*http.Request)) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", strings.NewReader(`{"Username":"alice","Pw":"wrong"}`))
	r.Header.Set("Content-Type", "application/json")
	configure(r)
	w := httptest.NewRecorder()
	server.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("login status = %d, want 401", w.Code)
	}
}

func lastLoginAudit(t *testing.T, store *MemoryStore) domain.AuditLog {
	t.Helper()
	store.mu.RLock()
	defer store.mu.RUnlock()
	if len(store.AuditLogs) == 0 {
		t.Fatal("no audit rows")
	}
	return store.AuditLogs[len(store.AuditLogs)-1]
}

func TestLoginLimiterIgnoresSpoofedForwardedForWithoutTrustedProxy(t *testing.T) {
	store := NewMemoryStore()
	server := NewServer(Config{}, store)
	for i := 0; i < loginFailureLimit; i++ {
		failLogin(t, server, func(r *http.Request) {
			r.RemoteAddr = "203.0.113.9:5555"
			r.Header.Set("X-Forwarded-For", "198.51.100."+string(rune('1'+i)))
		})
		if got := lastLoginAudit(t, store).RemoteIP; got != "203.0.113.9" {
			t.Fatalf("audit remote_ip = %q, want RemoteAddr", got)
		}
	}
	failLogin(t, server, func(r *http.Request) {
		r.RemoteAddr = "203.0.113.9:5555"
		r.Header.Set("X-Forwarded-For", "192.0.2.200")
	})
	if got := lastLoginAudit(t, store).Message; got != "login blocked" {
		t.Fatalf("rotating X-Forwarded-For escaped the limiter: audit message %q", got)
	}
}

func TestLoginLimiterUsesTrustedCFConnectingIP(t *testing.T) {
	store := NewMemoryStore()
	trusted := TrustedProxy{Headers: []string{"CF-Connecting-IP", "X-Forwarded-For"}, UseLeftmostIP: true}
	server := NewServer(Config{TrustedProxy: func() TrustedProxy { return trusted }}, store)
	proxied := func(ip string) func(*http.Request) {
		return func(r *http.Request) {
			r.RemoteAddr = "10.0.0.2:443"
			r.Header.Set("CF-Connecting-IP", ip)
			r.Header.Set("X-Forwarded-For", "192.0.2.1, "+ip)
		}
	}
	for i := 0; i < loginFailureLimit; i++ {
		failLogin(t, server, proxied("198.51.100.7"))
		if got := lastLoginAudit(t, store).RemoteIP; got != "198.51.100.7" {
			t.Fatalf("audit remote_ip = %q, want CF-Connecting-IP", got)
		}
	}
	failLogin(t, server, proxied("198.51.100.7"))
	if got := lastLoginAudit(t, store).Message; got != "login blocked" {
		t.Fatalf("same client not blocked: %q", got)
	}
	failLogin(t, server, proxied("198.51.100.8"))
	if got := lastLoginAudit(t, store).Message; got != "invalid credentials" {
		t.Fatalf("a different client behind the same proxy was blocked: %q", got)
	}

	// Settings are read per request: dropping the trust makes every client
	// share the proxy's address again.
	trusted = TrustedProxy{}
	failLogin(t, server, proxied("198.51.100.9"))
	if got := lastLoginAudit(t, store).RemoteIP; got != "10.0.0.2" {
		t.Fatalf("audit remote_ip after trust removed = %q", got)
	}
}

func settleLoginFailure(t *testing.T, limiter *loginFailureLimiter, username, clientIP string) {
	t.Helper()
	attempt := limiter.reserve(username, clientIP)
	if attempt == nil {
		t.Fatalf("reservation denied for %s at %s", username, clientIP)
	}
	attempt.settle(true)
}

func TestLoginFailureLimiterResetsCountsAfterWindow(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	limiter := newLoginFailureLimiter(func() time.Time { return now })
	const username, clientIP = "sample", "192.0.2.1"
	for i := 0; i < loginFailureLimit-1; i++ {
		settleLoginFailure(t, limiter, username, clientIP)
	}
	now = now.Add(loginFailureWindow)
	settleLoginFailure(t, limiter, username, clientIP)
	if got := limiter.entries[loginFailureKey(username, clientIP)].count; got != 1 {
		t.Fatalf("count after window = %d, want 1", got)
	}
	for i := 0; i < loginFailureLimit-1; i++ {
		settleLoginFailure(t, limiter, username, clientIP)
	}
	now = now.Add(loginFailureBlockDuration - time.Nanosecond)
	if limiter.reserve(username, clientIP) != nil {
		t.Fatal("limit within one window did not block")
	}
	now = now.Add(time.Nanosecond)
	if limiter.reserve(username, clientIP) == nil {
		t.Fatal("block outlived its duration")
	}
}

func TestLoginFailureLimiterGraduatesBlocks(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	limiter := newLoginFailureLimiter(func() time.Time { return now })
	const username, clientIP = "sample", "192.0.2.1"
	pair := loginFailureKey(username, clientIP)
	block := func(want time.Duration) {
		t.Helper()
		for range loginFailureLimit {
			settleLoginFailure(t, limiter, username, clientIP)
		}
		if got := limiter.entries[pair].blockedTill.Sub(now); got != want {
			t.Fatalf("pair block duration = %v, want %v", got, want)
		}
		now = now.Add(want)
	}
	for _, duration := range []time.Duration{
		loginFailureBlockDuration,
		2 * loginFailureBlockDuration,
		4 * loginFailureBlockDuration,
		8 * loginFailureBlockDuration,
		loginFailureMaxBlockDuration,
		loginFailureMaxBlockDuration,
	} {
		block(duration)
	}
	now = now.Add(loginFailureWindow)
	block(loginFailureBlockDuration)
}

func TestLoginFailureLimiterSweepsExpiredEntries(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	limiter := newLoginFailureLimiter(func() time.Time { return now })
	for index := range loginFailureUserLimit {
		settleLoginFailure(t, limiter, "sample", "192.0.2."+strconv.Itoa(index+1))
	}
	if limiter.reserve("sample", "192.0.2.100") != nil {
		t.Fatal("user budget did not span addresses")
	}
	settleLoginFailure(t, limiter, "held", "192.0.2.101")
	held := limiter.reserve("held", "192.0.2.101")
	if held == nil {
		t.Fatal("expected a reservation to hold through expiry")
	}
	now = now.Add(loginFailureBlockDuration + loginFailureWindow + time.Nanosecond)
	settleLoginFailure(t, limiter, "sample", "192.0.2.100")
	if got := len(limiter.entries); got != 6 {
		t.Fatalf("entries after sweep = %d, want 6 including held budgets", got)
	}
	held.settle(false)
	if got := len(limiter.entries); got != 3 {
		t.Fatalf("entries after settling expired reservation = %d, want 3", got)
	}
}

func TestLoginFailureLimiterIsBounded(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	l := newLoginFailureLimiter(func() time.Time { return now })
	l.maxEntries = 3
	for range loginFailureLimit {
		settleLoginFailure(t, l, "held", "192.0.2.1")
	}
	if l.reserve("fresh", "192.0.2.1") != nil {
		t.Fatal("admission displaced unexpired entries")
	}
	if len(l.entries) != 3 {
		t.Fatalf("entries = %d, want cap 3", len(l.entries))
	}
	if entry := l.entries[loginFailureKey("held", "192.0.2.1")]; entry == nil || !entry.blockedTill.Equal(now.Add(loginFailureBlockDuration)) {
		t.Fatalf("held pair after denial = %+v, want active block", entry)
	}
}

func TestLoginFailureLimiterReclaimsExpiredEntriesAtCapacity(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	limiter := newLoginFailureLimiter(func() time.Time { return now })
	limiter.maxEntries = 3
	const username, clientIP = "fresh", "192.0.2.1"
	pair := loginFailureKey(username, clientIP)
	ip := loginBudget{clientIP: pair.clientIP, limit: loginFailureIPLimit}
	expiresAt := now.Add(time.Nanosecond)
	active := loginFailureKey("active", "192.0.2.2")
	limiter.entries[loginFailureKey("expired", clientIP)] = &loginFailureEntry{count: 1, expiresAt: expiresAt}
	limiter.entries[ip] = &loginFailureEntry{count: 1, expiresAt: expiresAt}
	limiter.entries[active] = &loginFailureEntry{count: 1, expiresAt: expiresAt.Add(time.Nanosecond)}
	limiter.sweepLocked(now)

	now = expiresAt
	if limiter.reserve(username, clientIP) != nil {
		t.Fatal("admission exceeded capacity after reclaiming the shared IP entry")
	}
	if entry := limiter.entries[active]; len(limiter.entries) != 1 || entry == nil || entry.count != 1 {
		t.Fatalf("entries after reclamation = %d, want only the active failure", len(limiter.entries))
	}
	now = now.Add(time.Nanosecond)
	attempt := limiter.reserve(username, clientIP)
	if attempt == nil {
		t.Fatal("admission denied despite enough expired entries")
	}
	attempt.settle(false)
}

func TestLoginFailureLimiterSuccessPreservesOtherAttempts(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	limiter := newLoginFailureLimiter(func() time.Time { return now })
	const username, clientIP = "sample", "192.0.2.1"
	settleLoginFailure(t, limiter, username, clientIP)
	successful := limiter.reserve(username, clientIP)
	pending := limiter.reserve(username, clientIP)
	if successful == nil || pending == nil {
		t.Fatal("expected both reservations to fit")
	}
	defer pending.settle(false)
	successful.settle(false)
	for _, budget := range successful.budgets {
		if entry := limiter.entries[budget]; entry == nil || entry.count != 1 || entry.inFlight != 1 {
			t.Fatalf("budget %d after success = %+v, want one failure and one reservation", budget.limit, entry)
		}
	}
}

func TestLoginFailureLimiterSettlesRemainingBudgets(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	limiter := newLoginFailureLimiter(func() time.Time { return now })
	attempt := limiter.reserve("sample", "192.0.2.1")
	if attempt == nil {
		t.Fatal("expected a reservation")
	}
	delete(limiter.entries, attempt.budgets[0])
	attempt.settle(false)
	if got := len(limiter.entries); got != 0 {
		t.Fatalf("entries after settlement with a missing budget = %d, want 0", got)
	}
}
