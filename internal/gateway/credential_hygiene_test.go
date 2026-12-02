package gateway

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestGatewayBaseUsesConfiguredProxy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, host, proto, public, want string
		trusted                         bool
	}{
		{name: "direct", host: "edge.test", proto: "https", want: "http://gateway.test:8090/emby"},
		{name: "nearest hop", host: "inner.test, Edge.TEST:443", proto: "http, HTTPS", trusted: true, want: "https://edge.test/emby"},
		{name: "invalid host and scheme", host: "edge.test:abc", proto: "ftp", trusted: true, want: "http://gateway.test:8090/emby"},
		{name: "IPv6 and port", host: "[2001:db8::1]:8443", proto: "https", trusted: true, want: "https://[2001:db8::1]:8443/emby"},
		{name: "configured public URL", host: "edge.test", proto: "https", public: "https://public.test/media/emby", trusted: true, want: "https://public.test/media/emby"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := NewServer(Config{PublicBaseURL: test.public, TrustedProxy: func() TrustedProxy {
				if test.trusted {
					return TrustedProxy{Headers: []string{"X-Forwarded-For"}, UseLeftmostIP: true}
				}
				return TrustedProxy{}
			}}, NewMemoryStore())
			req := httptest.NewRequest(http.MethodGet, "http://gateway.test:8090/emby/", nil)
			req.Header.Add("X-Forwarded-Host", "first.test")
			req.Header.Add("X-Forwarded-Host", test.host)
			req.Header.Add("X-Forwarded-Proto", "http")
			req.Header.Add("X-Forwarded-Proto", test.proto)
			if got := srv.gatewayBaseForRequest(req); got != test.want {
				t.Fatalf("gateway base = %q, want %q", got, test.want)
			}
		})
	}
}

func TestUpstreamRequestFiltersForwardingHeaders(t *testing.T) {
	t.Parallel()
	srv := NewServer(Config{}, NewMemoryStore())
	target := &url.URL{Scheme: "https", Host: "upstream.test", Path: "/Items"}
	inbound := http.Header{
		"Forwarded":        {"for=192.0.2.10"},
		"X-Forwarded-For":  {"192.0.2.10"},
		"X-Forwarded-Host": {"gateway.test"},
		"X-Forwarded-Port": {"443"},
		"X-Real-Ip":        {"192.0.2.10"},
		"Accept":           {"application/json"},
	}
	req, err := srv.newUpstreamRequest(t.Context(), http.MethodGet, target, nil, inbound, http.Header{"x-forwarded-proto": {"https"}}, upstreamRequestSnapshot{token: "fixture-marker"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Port", "X-Real-Ip", "x-forwarded-proto"} {
		if _, found := req.Header[name]; found {
			t.Errorf("copied %s to upstream", name)
		}
	}
	if req.Header.Get("Accept") != "application/json" || req.Header.Get("X-Emby-Token") != "fixture-marker" {
		t.Fatalf("expected Accept and upstream authentication, got %v", req.Header)
	}
	if inbound.Get("X-Forwarded-For") == "" {
		t.Fatal("inbound headers were mutated")
	}
}

func TestProxyTextScrubsCredentialsBeforeWriting(t *testing.T) {
	t.Parallel()
	const marker = "fixture-marker"
	tests := []struct {
		name, contentType, encoding, body, want string
		status, wantStatus                      int
	}{
		{name: "text", contentType: "text/plain; charset=utf-8", body: "Reference: " + marker, want: "Reference: [redacted]", status: http.StatusOK, wantStatus: http.StatusOK},
		{name: "XML", contentType: "application/example+xml", body: "<reference>" + marker + "</reference>", want: "<reference>[redacted]</reference>", status: http.StatusNotFound, wantStatus: http.StatusNotFound},
		{name: "escaped text", contentType: "text/html", body: "<p>&#102;ixture-marker</p>", status: http.StatusOK, wantStatus: http.StatusBadGateway},
		{name: "percent escapes", contentType: "text/plain", body: "100% complete. Reference: %66ixture-marker", status: http.StatusOK, wantStatus: http.StatusBadGateway},
		{name: "unsupported encoding", contentType: "text/plain", encoding: "br", body: "reference", status: http.StatusOK, wantStatus: http.StatusBadGateway},
		{name: "oversize", contentType: "text/plain", body: strings.Repeat("x", proxyJSONLimit+1), status: http.StatusOK, wantStatus: http.StatusBadGateway},
		{name: "partial", contentType: "text/plain", body: "reference", status: http.StatusPartialContent, wantStatus: http.StatusBadGateway},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := NewServer(Config{}, NewMemoryStore())
			upstreamReq := httptest.NewRequest(http.MethodGet, "https://upstream.test/Items", nil)
			resp := &http.Response{
				StatusCode: test.status,
				Header:     http.Header{"Content-Type": {test.contentType}, "Etag": {`"fixture"`}},
				Body:       io.NopCloser(strings.NewReader(test.body)),
				Request:    upstreamReq,
			}
			if test.encoding != "" {
				resp.Header.Set("Content-Encoding", test.encoding)
			}
			recorder := httptest.NewRecorder()
			clientReq := httptest.NewRequest(http.MethodGet, "https://gateway.test/emby/Items", nil)
			srv.writeProxyResponseWithSnapshot(recorder, clientReq, "/Items", resp, testSession(), upstreamRequestSnapshot{token: marker}, "viewer-marker", "https://gateway.test/emby")
			if recorder.Code != test.wantStatus {
				t.Errorf("status = %d, want %d", recorder.Code, test.wantStatus)
			}
			if test.want != "" && recorder.Body.String() != test.want {
				t.Errorf("body = %q, want %q", recorder.Body.String(), test.want)
			}
			if strings.Contains(recorder.Body.String(), marker) || strings.Contains(recorder.Body.String(), "viewer-marker") {
				t.Error("response contains a credential marker")
			}
			if recorder.Header().Get("ETag") != "" || recorder.Header().Get("Content-Encoding") != "" {
				t.Error("response retained upstream text representation headers")
			}
		})
	}
}

func TestDownloadFallbackChecksDerivedPathPolicies(t *testing.T) {
	t.Parallel()
	const playbackPath = "/Items/fixture/PlaybackInfo"
	const mediaPath = "/Videos/fixture/original.mkv"
	tests := []struct {
		name, clientMethod, policyMethod, policyPath string
		wantRequests                                 string
	}{
		{name: "PlaybackInfo", clientMethod: http.MethodGet, policyMethod: http.MethodPost, policyPath: playbackPath},
		{name: "media GET", clientMethod: http.MethodGet, policyMethod: http.MethodGet, policyPath: mediaPath, wantRequests: "POST " + playbackPath},
		{name: "media HEAD", clientMethod: http.MethodHead, policyMethod: http.MethodHead, policyPath: mediaPath, wantRequests: "POST " + playbackPath},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var requests []string
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req.Method+" "+req.URL.Path)
				body := `{"MediaSources":[{"Id":"fixture","DirectStreamUrl":"` + mediaPath + `","SupportsDirectStream":true}]}`
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			store := NewMemoryStore()
			store.PathPolicies = []PathPolicy{{Method: test.policyMethod, Path: test.policyPath, Action: "deny", Enabled: true}}
			srv := NewServer(Config{HTTPClient: client}, store)
			req := httptest.NewRequest(test.clientMethod, "https://gateway.test/emby/Items/fixture/Download", nil)
			_, err := srv.tryDownloadDirectStreamFallback(req, "/Items/fixture/Download", testSession(), upstreamRequestSnapshot{baseURL: "https://upstream.test", token: "fixture-marker"}, "viewer-marker")
			if !errors.Is(err, errDownloadFallbackUnavailable) {
				t.Errorf("fallback error = %v, want %v", err, errDownloadFallbackUnavailable)
			}
			if got := strings.Join(requests, ", "); got != test.wantRequests {
				t.Errorf("derived requests = %q, want %q", got, test.wantRequests)
			}
		})
	}
}

func TestDownloadFallbackRebuildsRequestsAfterRefresh(t *testing.T) {
	t.Parallel()
	const playbackPath = "/Items/fixture/PlaybackInfo"
	const mediaPath = "/Videos/fixture/original clip+notes.mkv"
	const escapedMediaPath = "/Videos/fixture/original%20clip%2Bnotes.mkv"
	const stale, fresh = "previous-fixture-marker", "backend-token"
	for _, expiredPath := range []string{playbackPath, mediaPath} {
		t.Run(expiredPath, func(t *testing.T) {
			store := testStore("https://upstream.test")
			upstream := testUpstreamSnapshot("https://upstream.test")
			upstream.token = stale
			hits := make(map[string]int)
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				status, body := http.StatusOK, ""
				path, token := req.URL.Path, req.Header.Get("X-Emby-Token")
				hits[path]++
				switch path {
				case "/System/Info":
					if token == stale {
						status = http.StatusUnauthorized
					}
				case playbackPath:
					body = `{"MediaSources":[{"Id":"fixture","DirectStreamUrl":"` + escapedMediaPath + `/?reference=` + token + `","SupportsDirectStream":true}]}`
				case mediaPath:
					if got := req.URL.EscapedPath(); got != escapedMediaPath {
						t.Errorf("media path = %q, want %q", got, escapedMediaPath)
					}
					if got := req.URL.Query().Get("reference"); got != token {
						t.Errorf("media reference = %q, want current marker %q", got, token)
					}
				default:
					return nil, errors.New("unexpected fixture request")
				}
				if path == expiredPath {
					if token == stale {
						status = http.StatusUnauthorized
					} else if token != fresh {
						t.Errorf("retry token = %q, want %q", token, fresh)
					}
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			srv := NewServer(Config{HTTPClient: client}, store)
			req := httptest.NewRequest(http.MethodGet, "https://gateway.test/emby/Items/fixture/Download", nil)
			result, err := srv.tryDownloadDirectStreamFallback(req, "/Items/fixture/Download", testSession(), upstream, "viewer-marker")
			if err != nil {
				t.Fatal(err)
			}
			defer result.resp.Body.Close()
			if result.resp.StatusCode != http.StatusOK || result.upstream.token != fresh || hits[expiredPath] != 2 || hits["/System/Info"] != 1 {
				t.Fatalf("fallback status = %d, request counts = %v", result.resp.StatusCode, hits)
			}
		})
	}
}
