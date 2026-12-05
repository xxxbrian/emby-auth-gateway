package embyweb

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	injectAssetRel    = "modules/emby-apiclient/connectionmanager.js"
	injectPremiereRel = "embypremiere/embypremiere.js" // second injected asset
)

// newInjectServer seeds both injected assets and returns the server plus the
// connectionmanager source path.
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

// rewrite replaces the asset and bumps its mtime, the cache invalidation key.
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

// Both injected assets must stay cached for one host: keying by host alone let
// the second asset evict the first, so the first was a permanent miss. The same
// serves the host dimension: each host gets its own body and ETag.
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
	// The first asset survived both later stores and revalidates from cache;
	// three distinct (host, asset) variants are retained.
	if size := injectCacheSize(s); size != 3 {
		t.Fatalf("cache size=%d want 3", size)
	}
	etag := one.Header().Get("ETag")
	again := serveInject(s, injectAssetRel, "one.example", "")
	if b := again.Body.String(); etag == "" || etag == two.Header().Get("ETag") || etag != again.Header().Get("ETag") || b != one.Body.String() || one.Header().Get("Vary") != "Host" {
		t.Fatalf("repeat body=%q etags %q %q vary=%q", b, etag, two.Header().Get("ETag"), one.Header().Get("Vary"))
	}
	if rr := serveInject(s, injectAssetRel, "one.example", etag); rr.Code != http.StatusNotModified || rr.Body.Len() != 0 || rr.Header().Get("ETag") != etag {
		t.Fatalf("conditional code=%d body=%q etag=%q", rr.Code, rr.Body.String(), rr.Header().Get("ETag"))
	}
}

// A changed, oversized, or evicted asset must be a cache miss: serve-time
// rewriting may never pin a previous release or serve bytes past the limit.
func TestHostInjectCacheMissesAreCorrect(t *testing.T) {
	s, path := newInjectServer(t)
	before := serveInject(s, injectAssetRel, "media.example", "")
	rewrite(t, path, `u="https://mb3admin.com/v2"`, time.Second)
	after := serveInject(s, injectAssetRel, "media.example", "")
	if !strings.Contains(after.Body.String(), "/v2") || after.Header().Get("ETag") == before.Header().Get("ETag") {
		t.Fatalf("stale body=%q etag=%q", after.Body.String(), after.Header().Get("ETag"))
	}
	for i := 0; i < hostInjectCacheLimit*3; i++ {
		host := "host" + string(rune('a'+i%26)) + ".example"
		if rr := serveInject(s, injectAssetRel, host, ""); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), host) {
			t.Fatalf("host %q code=%d body=%q", host, rr.Code, rr.Body.String())
		}
	}
	if injectCacheSize(s) > hostInjectCacheLimit {
		t.Fatalf("cache size=%d limit=%d", injectCacheSize(s), hostInjectCacheLimit)
	}
	rewrite(t, path, strings.Repeat("x", int(maxInjectFileBytes)+1), 2*time.Second)
	if got := serveInject(s, injectAssetRel, "media.example", "").Code; got != http.StatusNotFound {
		t.Fatalf("oversized asset code=%d want 404", got)
	}
}
