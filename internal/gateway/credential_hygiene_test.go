package gateway

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/pathpolicy"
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
		{name: "layered entities", contentType: "text/html", body: "<p>&amp;#102;ixture-marker</p>", status: http.StatusOK, wantStatus: http.StatusBadGateway},
		{name: "percent escapes", contentType: "text/plain", body: "100% complete. Reference: %66ixture-marker", status: http.StatusOK, wantStatus: http.StatusBadGateway},
		{name: "unsupported encoding", contentType: "text/plain", encoding: "br", body: "reference", status: http.StatusOK, wantStatus: http.StatusBadGateway},
		{name: "oversize", contentType: "text/plain", body: strings.Repeat("x", proxyJSONLimit+1), status: http.StatusOK, wantStatus: http.StatusBadGateway},
		{name: "partial", contentType: "text/plain", body: "reference", status: http.StatusPartialContent, wantStatus: http.StatusBadGateway},
		{name: "malformed text declaration", contentType: "Text/Plain invalid; charset=utf-8", body: "Fixture notice", status: http.StatusOK, wantStatus: http.StatusBadGateway},
		{name: "missing text subtype", contentType: "text", body: "Fixture notice", status: http.StatusOK, wantStatus: http.StatusBadGateway},
		{name: "malformed XML declaration", contentType: "application/fixture document+xml; charset=utf-8", body: "<notice>Fixture</notice>", status: http.StatusOK, wantStatus: http.StatusBadGateway},
		{name: "malformed XML with trailing text", contentType: "application/xml invalid; charset=utf-8", body: "<notice>Fixture</notice>", status: http.StatusOK, wantStatus: http.StatusBadGateway},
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

func TestProxyTextContentTypeAtPlaylistPath(t *testing.T) {
	t.Parallel()
	const rel = "/Videos/fixture/main.m3u8"
	const gatewayBase = "https://gateway.test/emby"
	tests := []struct {
		name, contentType, body, wantBody, wantCache string
		status, wantStatus                           int
	}{
		{
			name: "playlist", contentType: "text/plain; charset=utf-8",
			body:      "#EXTM3U\n#EXTINF:1,\nsegment.ts\n",
			wantBody:  "#EXTM3U\n#EXTINF:1,\n" + gatewayBase + "/Videos/fixture/segment.ts\n",
			wantCache: "private, no-store",
			status:    http.StatusOK, wantStatus: http.StatusOK,
		},
		{
			name: "HTML", contentType: "text/html", body: "<p>Fixture notice</p>",
			wantBody: "<p>Fixture notice</p>", wantCache: "private, no-store",
			status: http.StatusOK, wantStatus: http.StatusOK,
		},
		{
			name: "XML", contentType: "application/xml", body: "<notice>Fixture</notice>",
			wantBody: "<notice>Fixture</notice>", wantCache: "private, no-store",
			status: http.StatusOK, wantStatus: http.StatusOK,
		},
		{
			name: "text error", contentType: "text/plain", body: "Fixture unavailable",
			wantBody: "Fixture unavailable", wantCache: "private, no-store",
			status: http.StatusNotFound, wantStatus: http.StatusNotFound,
		},
		{
			name: "malformed text", contentType: "text/plain; charset", body: "Fixture notice",
			wantBody: "response read failed\n", wantCache: "no-store",
			status: http.StatusOK, wantStatus: http.StatusBadGateway,
		},
		{
			name: "malformed XML", contentType: "application/example+xml invalid", body: "<notice>Fixture</notice>",
			wantBody: "response read failed\n", wantCache: "no-store",
			status: http.StatusOK, wantStatus: http.StatusBadGateway,
		},
	}
	srv := NewServer(Config{}, NewMemoryStore())
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, gatewayBase+rel, nil)
			resp := &http.Response{
				StatusCode:    test.status,
				Header:        http.Header{"Content-Type": {test.contentType}},
				Body:          io.NopCloser(strings.NewReader(test.body)),
				ContentLength: int64(len(test.body)),
				Request:       httptest.NewRequest(http.MethodGet, "https://upstream.test"+rel, nil),
			}
			recorder := httptest.NewRecorder()
			srv.writeProxyResponseWithSnapshot(recorder, req, rel, resp, testSession(), upstreamRequestSnapshot{}, "", gatewayBase)
			if recorder.Code != test.wantStatus || recorder.Body.String() != test.wantBody {
				t.Errorf("response = %d %q, want %d %q", recorder.Code, recorder.Body.String(), test.wantStatus, test.wantBody)
			}
			if got := recorder.Header().Get("Cache-Control"); got != test.wantCache {
				t.Errorf("Cache-Control = %q, want %q", got, test.wantCache)
			}
		})
	}
}

func TestProxyTextRejectsMalformedContentTypes(t *testing.T) {
	t.Parallel()
	const gatewayBase = "https://gateway.test/emby"
	const body = "<notice>Fixture</notice>"
	tests := []struct {
		name, contentType string
	}{
		{"quote", `application/xml"fixture`},
		{"comma", "text/xml,fixture"},
		{"space", "application/atom+xml fixture"},
		{"tab", "application/xml\tfixture"},
		{"bare text", "text"},
		{"bare text with parameter", "text;fixture"},
		{"bare text with space", "text fixture"},
		{"bare text with quote", `text"fixture`},
		{"uppercase bare text with comma", "TEXT,fixture"},
	}

	srv := NewServer(Config{}, NewMemoryStore())
	for _, rel := range []string{"/Items", "/Videos/fixture/main.m3u8"} {
		t.Run(rel, func(t *testing.T) {
			for _, test := range tests {
				t.Run(test.name, func(t *testing.T) {
					req := httptest.NewRequest(http.MethodGet, gatewayBase+rel, nil)
					resp := &http.Response{
						StatusCode:    http.StatusOK,
						Header:        http.Header{"Content-Type": {test.contentType}},
						Body:          io.NopCloser(strings.NewReader(body)),
						ContentLength: int64(len(body)),
						Request:       httptest.NewRequest(http.MethodGet, "https://upstream.test"+rel, nil),
					}
					recorder := httptest.NewRecorder()
					srv.writeProxyResponseWithSnapshot(recorder, req, rel, resp, testSession(), upstreamRequestSnapshot{}, "", gatewayBase)
					if recorder.Code != http.StatusBadGateway || recorder.Body.String() != "response read failed\n" {
						t.Errorf("response = %d %q, want 502 with generic read failure", recorder.Code, recorder.Body.String())
					}
					if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
						t.Errorf("Cache-Control = %q, want no-store", got)
					}
				})
			}
		})
	}
}

func TestProxyRefetchUsesRefreshedUpstreamSnapshot(t *testing.T) {
	t.Parallel()
	const upstreamBase = "https://upstream.test"
	const freshUser, freshToken = "refreshed-fixture-user", "refreshed-fixture-token"
	const page = "fixture page"
	const streamPath = "/Videos/fixture/stream"
	const byteRange, ifRange = "bytes=0-3", `"fixture-tag"`
	wantAttempts := []struct{ userID, token, rangeValue, ifRangeValue string }{
		{"backend-user", "backend-token", byteRange, ifRange},
		{freshUser, freshToken, byteRange, ifRange},
		{freshUser, freshToken, "", ""},
	}
	attempts := 0
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, ""
		headers := make(http.Header)
		switch req.URL.Path {
		case "/System/Info":
			status = http.StatusUnauthorized
		case "/Users/AuthenticateByName":
			body = `{"AccessToken":"` + freshToken + `","ServerId":"backend-server","User":{"Id":"` + freshUser + `"}}`
		case "/Sessions/Logout":
			status = http.StatusNoContent
		case streamPath:
			if attempts >= len(wantAttempts) {
				return nil, errors.New("unexpected extra fixture request")
			}
			want := wantAttempts[attempts]
			attempts++
			if req.URL.Query().Get("UserId") != want.userID || req.Header.Get("X-Emby-Token") != want.token {
				t.Errorf("attempt %d used different credential snapshots for URL identity and authentication", attempts)
				return nil, errors.New("incoherent upstream fixture request")
			}
			if req.Header.Get("Range") != want.rangeValue || req.Header.Get("If-Range") != want.ifRangeValue {
				t.Errorf("attempt %d forwarded unexpected range headers", attempts)
			}
			headers.Set("Content-Type", "text/plain")
			switch attempts {
			case 1:
				status = http.StatusUnauthorized
			case 2:
				status, body = http.StatusPartialContent, page[:4]
				headers.Set("Content-Range", "bytes 0-3/12")
			case 3:
				body = page
			}
		default:
			return nil, errors.New("unexpected fixture path")
		}
		return &http.Response{StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: req}, nil
	})}
	store := testStore(upstreamBase)
	store.Sessions[HashToken("gateway-token")] = testSession()
	srv := NewServer(Config{HTTPClient: client}, store)
	req := httptest.NewRequest(http.MethodGet, "https://gateway.test/emby"+streamPath+"?UserId=gateway-user", nil)
	req.Header.Set("X-Emby-Token", "gateway-token")
	req.Header.Set("Range", byteRange)
	req.Header.Set("If-Range", ifRange)
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, req)
	if attempts != len(wantAttempts) || recorder.Code != http.StatusOK || recorder.Body.String() != page {
		t.Fatalf("after %d attempts response = %d %q, want %d %q", attempts, recorder.Code, recorder.Body.String(), http.StatusOK, page)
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
			store.PathPolicies = []pathpolicy.Policy{{Method: test.policyMethod, Path: test.policyPath, Action: "deny", Enabled: true}}
			srv := NewServer(Config{HTTPClient: client}, store)
			req := httptest.NewRequest(test.clientMethod, "https://gateway.test/emby/Items/fixture/Download", nil)
			ex := srv.testExchange(httptest.NewRecorder(), req, "/Items/fixture/Download", testSession())
			ex.upstream, ex.clientToken = upstreamRequestSnapshot{baseURL: "https://upstream.test", token: "fixture-marker"}, "viewer-marker"
			_, err := srv.tryDownloadDirectStreamFallback(ex)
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
	const downloadPath = "/Items/fixture/Download"
	const playbackPath = "/Items/fixture/PlaybackInfo"
	const mediaPath = "/Videos/fixture/original clip+notes.mkv/"
	const escapedMediaPath = "/Videos/fixture/original%20clip%2Bnotes.mkv/"
	const stale, fresh = "backend-token", "refreshed-fixture-marker"
	wantSource := MediaSourceRef("backend-server", "backend-user")
	for _, expiredPath := range []string{playbackPath, mediaPath} {
		t.Run(expiredPath, func(t *testing.T) {
			store := testStore("https://upstream.test")
			store.Sessions[HashToken("gateway-token")] = testSession()
			hits := make(map[string]int)
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				status, body := http.StatusOK, ""
				header := make(http.Header)
				path, token := req.URL.Path, req.Header.Get("X-Emby-Token")
				hits[path]++
				switch path {
				case downloadPath:
					status = http.StatusForbidden
				case "/System/Info":
					if token == stale {
						status = http.StatusUnauthorized
					}
				case playbackPath:
					body = `{"MediaSources":[{"Id":"fixture","DirectStreamUrl":"` + escapedMediaPath + `?reference=` + token + `","SupportsDirectStream":true}]}`
				case mediaPath:
					body = "media"
					header = http.Header{"Content-Type": {"video/mp4"}, "Content-Location": {"/Items/fixture?UserId=replacement-user&reference=" + token}}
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
						store.mu.Lock()
						source := store.UpstreamSources["source"]
						source.BackendToken, source.BackendUserID = fresh, "replacement-user"
						store.UpstreamSources["source"] = source
						store.mu.Unlock()
					} else if token != fresh {
						t.Errorf("retry token = %q, want %q", token, fresh)
					}
				}
				return &http.Response{StatusCode: status, Header: header, ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			srv := NewServer(Config{HTTPClient: client}, store)
			req := httptest.NewRequest(http.MethodGet, "https://gateway.test/emby"+downloadPath+"?api_key=gateway-token", nil)
			writer := httptest.NewRecorder()
			ex := srv.testExchange(writer, req, downloadPath, nil)
			srv.handleProxy(ex)
			if location := writer.Header().Get("Content-Location"); writer.Code != http.StatusOK || writer.Body.String() != "media" ||
				location != "https://gateway.test/emby/Items/fixture?UserId=gateway-user&reference=gateway-token" || hits[expiredPath] != 2 || hits["/System/Info"] != 1 {
				t.Fatalf("fallback = %d %q, location = %q, request counts = %v", writer.Code, writer.Body.String(), location, hits)
			}
			if ex.mediaSource != wantSource {
				t.Errorf("transfer source = %q, want primary %q", ex.mediaSource, wantSource)
			}
		})
	}
}
