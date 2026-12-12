package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

// rangeBackend serves a JSON body and a video with http.ServeContent, so it
// honours Range like Emby does, and records the Range of each request.
type rangeBackend struct {
	mu     sync.Mutex
	ranges map[string][]string
}

func (b *rangeBackend) seen(path string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.ranges[path]...)
}

const rangeBackendJSON = `{"Items":[{"Name":"Movies","ServerId":"backend-server"},{"Name":"Shows","ServerId":"backend-server"}],"TotalRecordCount":2}`

var rangeBackendVideo = bytes.Repeat([]byte("0123456789"), 100)

func newRangeGateway(t *testing.T) (*rangeBackend, string, string) {
	t.Helper()
	rb := &rangeBackend{ranges: map[string][]string{}}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rb.mu.Lock()
		rb.ranges[r.URL.Path] = append(rb.ranges[r.URL.Path], r.Header.Get("Range"))
		rb.mu.Unlock()
		switch r.URL.Path {
		case "/emby/Users/backend-user/Views":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader(rangeBackendJSON))
		case "/emby/Videos/v1/stream":
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(rangeBackendVideo))
		default:
			t.Errorf("unexpected backend request %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(backend.Close)

	store := testStore(backend.URL + "/emby")
	store.Users["u1"] = MemoryUser{GatewayUser: domain.GatewayUser{ID: "u1", Username: "alice", SyntheticUserID: "gateway-user", Enabled: true}, Password: "alice-pass"}
	source := store.UpstreamSources["source"]
	source.BackendToken, source.BackendUserID = "backend-token", "backend-user"
	store.UpstreamSources["source"] = source
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby", GatewayServerID: "gateway-server-id"}, store))
	t.Cleanup(gw.Close)

	loginResp := do(t, mustJSONLoginRequest(t, gw.URL+"/emby/Users/AuthenticateByName", `{"Username":"alice","Pw":"alice-pass"}`))
	var login map[string]any
	decodeJSON(t, loginResp.Body, &login)
	_ = loginResp.Body.Close()
	token, _ := login["AccessToken"].(string)
	if token == "" {
		t.Fatalf("login returned no token: %#v", login)
	}
	return rb, gw.URL, token
}

func rangeGet(t *testing.T, url, token, rangeValue string) (*http.Response, []byte) {
	t.Helper()
	req := mustRequest(t, http.MethodGet, url, nil)
	req.Header.Set("X-Emby-Token", token)
	if rangeValue != "" {
		req.Header.Set("Range", rangeValue)
	}
	resp := do(t, req)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

// assertWholeRewrittenJSON checks a 200 with the complete rewritten body and
// no header describing the upstream entity's bytes.
func assertWholeRewrittenJSON(t *testing.T, resp *http.Response, body []byte) {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Range"); got != "" {
		t.Fatalf("Content-Range = %q, want none", got)
	}
	if got := resp.Header.Get("Accept-Ranges"); got != "" {
		t.Fatalf("Accept-Ranges = %q, want none", got)
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" && cl != strconv.Itoa(len(body)) {
		t.Fatalf("Content-Length = %s, body has %d bytes", cl, len(body))
	}
	var views struct {
		Items []struct{ ServerId string }
	}
	if err := json.Unmarshal(body, &views); err != nil {
		t.Fatalf("body is not whole JSON: %v: %s", err, body)
	}
	if len(views.Items) != 2 || views.Items[0].ServerId != "gateway-server-id" || views.Items[1].ServerId != "gateway-server-id" {
		t.Fatalf("body not rewritten: %s", body)
	}
	if len(body) == len(rangeBackendJSON) {
		t.Fatal("test needs a rewrite that changes the body length")
	}
}

// A CDN slice larger than the API response comes back from Emby as a 206
// spanning the whole entity: it is served as the full 200 without a refetch.
func TestProxyRewrittenJSONIgnoresSliceSpanningWholeBody(t *testing.T) {
	rb, gw, token := newRangeGateway(t)
	resp, body := rangeGet(t, gw+"/emby/Users/gateway-user/Views", token, "bytes=0-1048575")
	assertWholeRewrittenJSON(t, resp, body)
	if got := rb.seen("/emby/Users/backend-user/Views"); len(got) != 1 || got[0] != "bytes=0-1048575" {
		t.Fatalf("backend ranges = %q, want one forwarded slice", got)
	}
}

// A true partial of a rewritten body is fetched again without Range.
func TestProxyRewrittenJSONRefetchesPartialRange(t *testing.T) {
	for _, rangeValue := range []string{"bytes=0-9", "bytes=20-", "bytes=99999-"} {
		t.Run(rangeValue, func(t *testing.T) {
			rb, gw, token := newRangeGateway(t)
			resp, body := rangeGet(t, gw+"/emby/Users/gateway-user/Views", token, rangeValue)
			assertWholeRewrittenJSON(t, resp, body)
			if got := rb.seen("/emby/Users/backend-user/Views"); len(got) != 2 || got[0] != rangeValue || got[1] != "" {
				t.Fatalf("backend ranges = %q, want the slice then a whole fetch", got)
			}
		})
	}
}

func TestProxyRewrittenJSONWithoutRangeIsUnchanged(t *testing.T) {
	rb, gw, token := newRangeGateway(t)
	resp, body := rangeGet(t, gw+"/emby/Users/gateway-user/Views", token, "")
	assertWholeRewrittenJSON(t, resp, body)
	if got := rb.seen("/emby/Users/backend-user/Views"); len(got) != 1 {
		t.Fatalf("backend requests = %d, want 1", len(got))
	}
}

// Media is not rewritten, so its ranges pass through untouched.
func TestProxyMediaRangePassesThrough(t *testing.T) {
	rb, gw, token := newRangeGateway(t)
	resp, body := rangeGet(t, gw+"/emby/Videos/v1/stream", token, "bytes=100-199")
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", resp.StatusCode)
	}
	if got, want := resp.Header.Get("Content-Range"), "bytes 100-199/1000"; got != want {
		t.Fatalf("Content-Range = %q, want %q", got, want)
	}
	if !bytes.Equal(body, rangeBackendVideo[100:200]) {
		t.Fatalf("body = %q", body)
	}
	if got := rb.seen("/emby/Videos/v1/stream"); len(got) != 1 || got[0] != "bytes=100-199" {
		t.Fatalf("backend ranges = %q", got)
	}
}

func TestNewUpstreamRequestForwardsRangeOnlyForGETAndHEAD(t *testing.T) {
	s := &Server{}
	inbound := http.Header{"Range": {"bytes=0-9"}, "If-Range": {`"tag"`}}
	target, err := url.Parse("http://backend.test/emby/Items")
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
		req, err := s.newUpstreamRequest(t.Context(), method, target, nil, inbound, nil, upstreamRequestSnapshot{})
		if err != nil {
			t.Fatal(err)
		}
		want := method != http.MethodPost
		if got := req.Header.Get("Range") != "" && req.Header.Get("If-Range") != ""; got != want {
			t.Fatalf("%s forwards Range = %v, want %v", method, got, want)
		}
	}
	if inbound.Get("Range") == "" {
		t.Fatal("inbound header was modified")
	}
}

func TestCompleteContentRange(t *testing.T) {
	cases := []struct {
		value string
		size  int64
		ok    bool
	}{
		{"bytes 0-852/853", 853, true},
		{" bytes 0-0/1 ", 1, true},
		{"bytes 0-851/853", 0, false},
		{"bytes 1-852/853", 0, false},
		{"bytes 0-852/*", 0, false},
		{"bytes */853", 0, false},
		{"items 0-852/853", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		size, ok := completeContentRange(c.value)
		if size != c.size || ok != c.ok {
			t.Errorf("completeContentRange(%q) = %d, %v; want %d, %v", c.value, size, ok, c.size, c.ok)
		}
	}
}

// HEAD of a rewritten body describes the whole 200 a GET would get.
func TestProxyRewrittenJSONHeadDropsUpstreamRange(t *testing.T) {
	_, gw, token := newRangeGateway(t)
	req := mustRequest(t, http.MethodHead, gw+"/emby/Users/gateway-user/Views", nil)
	req.Header.Set("X-Emby-Token", token)
	req.Header.Set("Range", "bytes=0-9")
	resp := do(t, req)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Range") != "" || resp.Header.Get("Accept-Ranges") != "" {
		t.Fatalf("HEAD = %d Content-Range=%q Accept-Ranges=%q", resp.StatusCode, resp.Header.Get("Content-Range"), resp.Header.Get("Accept-Ranges"))
	}
	if cl := resp.Header.Get("Content-Length"); cl == "10" || cl == strconv.Itoa(len(rangeBackendJSON)) {
		t.Fatalf("HEAD Content-Length = %s describes the upstream body", cl)
	}
}
