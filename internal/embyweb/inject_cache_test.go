package embyweb

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	injectAssetRel    = "modules/emby-apiclient/connectionmanager.js"
	injectPremiereRel = "embypremiere/embypremiere.js" // second injected asset
)

// newInjectServer seeds both injected assets and returns the connectionmanager
// source path, the only asset these tests rewrite.
func newInjectServer(t *testing.T) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	writeReadyTree(t, root, map[string]string{
		injectAssetRel:    `u="https://mb3admin.com/api"`,
		injectPremiereRel: `h="mb3admin.com"`,
	})
	s, err := New(Config{GatewayBasePath: "/emby", AssetsRoot: root, PublicBaseURL: "https://fallback.example/emby"})
	if err != nil {
		t.Fatal(err)
	}
	return s, filepath.Join(root, filepath.FromSlash(injectAssetRel))
}

func serveInject(s *Server, rel, host, ifNoneMatch string) *httptest.ResponseRecorder {
	rr, req := httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/emby/web/"+rel, nil)
	req.Host = host
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	s.ServeHTTP(rr, req)
	return rr
}

// rewrite replaces the asset and bumps its mtime, the ordinary invalidation key.
func rewrite(t *testing.T, path, body string, after time.Duration) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	mtime := time.Now().Add(after)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// Both injected assets stay cached for one host, each host keeps its own body
// and ETag, and a repeat or conditional request hits the same variant.
func TestHostInjectCacheVariantIsolationAndRevalidation(t *testing.T) {
	s, _ := newInjectServer(t)
	one := serveInject(s, injectAssetRel, "one.example", "")
	premiere := serveInject(s, injectPremiereRel, "one.example", "")
	two := serveInject(s, injectAssetRel, "two.example", "")
	for _, tc := range []struct {
		rr   *httptest.ResponseRecorder
		host string
	}{{one, "one.example"}, {premiere, "one.example"}, {two, "two.example"}} {
		if b := tc.rr.Body.String(); !strings.Contains(b, tc.host) || strings.Contains(b, "mb3admin.com") {
			t.Fatalf("%s body=%q", tc.host, b)
		}
	}
	if size := s.injectCache.size(); size != 3 {
		t.Fatalf("cache size=%d want 3", size)
	}
	etag := one.Header().Get("ETag")
	if b := serveInject(s, injectAssetRel, "one.example", "").Body.String(); etag == "" ||
		etag == two.Header().Get("ETag") || etag != one.Header().Get("ETag") || b != one.Body.String() ||
		one.Header().Get("Vary") != "Host" {
		t.Fatalf("repeat body=%q etags %q %q vary=%q", b, etag, two.Header().Get("ETag"), one.Header().Get("Vary"))
	}
	if rr := serveInject(s, injectAssetRel, "one.example", etag); rr.Code != http.StatusNotModified || rr.Body.Len() != 0 || rr.Header().Get("ETag") != etag {
		t.Fatalf("conditional code=%d body=%q etag=%q", rr.Code, rr.Body.String(), rr.Header().Get("ETag"))
	}
}

// A changed file invalidates the entry, the entry count is bounded, eviction
// really runs, and an oversized source still 404s before any caching.
func TestHostInjectCacheInvalidatesAndStaysBounded(t *testing.T) {
	s, path := newInjectServer(t)
	before := serveInject(s, injectAssetRel, "media.example", "")
	rewrite(t, path, `u="https://mb3admin.com/v2"`, time.Second)
	if after := serveInject(s, injectAssetRel, "media.example", ""); !strings.Contains(after.Body.String(), "/v2") ||
		after.Header().Get("ETag") == before.Header().Get("ETag") {
		t.Fatalf("stale body=%q etag=%q", after.Body.String(), after.Header().Get("ETag"))
	}
	evicted := false
	for i := 0; i < hostInjectCacheLimit*2; i++ {
		host := "host" + strconv.Itoa(i) + ".example"
		if rr := serveInject(s, injectAssetRel, host, ""); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), host) {
			t.Fatalf("host %q code=%d body=%q", host, rr.Code, rr.Body.String())
		}
		if size := s.injectCache.size(); size > hostInjectCacheLimit {
			t.Fatalf("cache size=%d limit=%d", size, hostInjectCacheLimit)
		} else if size == 1 {
			evicted = true
		}
	}
	if !evicted {
		t.Fatal("eviction never ran")
	}
	rewrite(t, path, strings.Repeat("x", int(maxInjectFileBytes)+1), 2*time.Second)
	if got := serveInject(s, injectAssetRel, "media.example", "").Code; got != http.StatusNotFound {
		t.Fatalf("oversized source code=%d want 404", got)
	}
}

// Retained rewritten bytes are bounded independently of the entry count, and a
// rewrite too large to cache is still served.
func TestHostInjectCacheBoundsRetainedBytes(t *testing.T) {
	s, path := newInjectServer(t)
	rewrite(t, path, strings.Repeat(`u="https://mb3admin.com/a" `, 40000), time.Second)
	for i := 0; i < 4; i++ {
		if rr := serveInject(s, injectAssetRel, "host"+strconv.Itoa(i)+".example", ""); rr.Code != http.StatusOK {
			t.Fatalf("host %d code=%d", i, rr.Code)
		} else if retained := s.injectCache.retained(); retained > hostInjectCacheBytes {
			t.Fatalf("retained=%d budget=%d", retained, hostInjectCacheBytes)
		}
	}
	rewrite(t, path, strings.Repeat("x", hostInjectCacheBytes+1), 2*time.Second)
	if rr := serveInject(s, injectAssetRel, "media.example", ""); rr.Code != http.StatusOK || rr.Body.Len() == 0 || s.injectCache.retained() != 0 {
		t.Fatalf("large output code=%d len=%d retained=%d", rr.Code, rr.Body.Len(), s.injectCache.retained())
	}
}

// An atomic replacement that preserves size and mtime must not answer 304 for
// the previous strong ETag.
func TestHostInjectCacheInvalidatesOnPreservedMetadata(t *testing.T) {
	s, path := newInjectServer(t)
	etag := serveInject(s, injectAssetRel, "media.example", "").Header().Get("ETag")
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(`u="https://mb3admin.com/zzz"`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	if rr := serveInject(s, injectAssetRel, "media.example", etag); rr.Code != http.StatusOK ||
		rr.Header().Get("ETag") == etag || !strings.Contains(rr.Body.String(), "/zzz") {
		t.Fatalf("preserved-metadata replacement: code=%d body=%q etag=%q", rr.Code, rr.Body.String(), rr.Header().Get("ETag"))
	}
}
