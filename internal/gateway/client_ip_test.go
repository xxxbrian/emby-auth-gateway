package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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

func lastLoginAudit(t *testing.T, store *MemoryStore) AuditLog {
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

func TestLoginFailureKeyGroupsIPv6Prefix(t *testing.T) {
	t.Parallel()
	key := loginFailureKey("sample", "2001:db8:1:2::1")
	if got := loginFailureKey(" SAMPLE ", "2001:db8:1:2::2"); got != key {
		t.Fatal("addresses in the same IPv6 /64 have different keys")
	}
	if got := loginFailureKey("sample", "2001:db8:1:3::1"); got == key {
		t.Fatal("addresses in different IPv6 /64s share a key")
	}
}

func TestLoginFailureLimiterBlockDurationAndWindow(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	l := newLoginFailureLimiter(func() time.Time { return now })
	const username, clientIP = "sample", "192.0.2.1"
	fail := func() {
		t.Helper()
		attempt := l.reserve(username, clientIP)
		if attempt == nil {
			t.Fatal("reservation denied before the failure limit")
		}
		attempt.settle(true)
	}
	for round := range 6 {
		for range loginFailureLimit {
			fail()
		}
		delay := min(loginFailureBlockDuration<<round, loginFailureMaxBlockDuration)
		now = now.Add(delay - time.Nanosecond)
		if l.reserve(username, clientIP) != nil {
			t.Fatalf("block %d ended before %s", round+1, delay)
		}
		now = now.Add(time.Nanosecond)
	}
	for range loginFailureLimit - 1 {
		fail()
	}
	now = now.Add(loginFailureWindow)
	key := loginFailureKey(username, clientIP)
	fail()
	if got := l.entries[key].count; got != 1 {
		t.Fatalf("count after window = %d, want 1", got)
	}
	for range loginFailureLimit - 1 {
		fail()
	}
	if got, want := l.entries[key].blockedTill, now.Add(loginFailureBlockDuration); !got.Equal(want) {
		t.Fatalf("block after an expired window ends at %s, want %s", got, want)
	}
}

func TestLoginFailureLimiterIsBounded(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	l := newLoginFailureLimiter(func() time.Time { return now })
	l.maxEntries = 3
	const clientIP = "192.0.2.1"
	attempt := l.reserve("held", clientIP)
	if attempt == nil {
		t.Fatal("initial reservation denied")
	}
	now = now.Add(loginFailureWindow)
	if l.reserve("fresh", clientIP) != nil {
		t.Fatal("admission displaced an in-flight reservation")
	}
	attempt.settle(true)
	if l.reserve("fresh", clientIP) != nil {
		t.Fatal("admission displaced unexpired failure history")
	}
	if len(l.entries) != l.maxEntries {
		t.Fatalf("entries = %d, want cap %d", len(l.entries), l.maxEntries)
	}
	now = now.Add(loginFailureWindow)
	fresh := l.reserve("fresh", clientIP)
	if fresh == nil {
		t.Fatal("expired history was not swept")
	}
	fresh.settle(false)
	if len(l.entries) != 0 {
		t.Fatalf("entries after release = %d, want 0", len(l.entries))
	}
}
