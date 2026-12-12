package gateway

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

func TestLocalDisplayPreferencesUsePersonalizedCachePolicy(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	store.Sessions[HashToken("gateway-token")] = testSession()
	server := NewServer(Config{GatewayBasePath: "/emby"}, store)
	req := lifecycleGatewayRequest("/emby/DisplayPreferences/home")
	req.Header.Set("X-MediaBrowser-Token", "gateway-token")
	writer := httptest.NewRecorder()
	server.ServeHTTP(writer, req)
	assertPersonalizedHeaders(t, writer.Header(), "X-MediaBrowser-Token")
	if writer.Code != http.StatusOK || writer.Body.String() != "{}\n" {
		t.Fatalf("status/body = %d/%q", writer.Code, writer.Body.String())
	}
}

func TestProxyRewrittenResponsePolicy(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, method, rel, contentType, body, wantBody string
		status, wantStatus                             int
	}{
		{name: "json", method: http.MethodGet, rel: "/Items/item", contentType: "application/json", body: `{"Id":"item"}`, wantBody: "{\"Id\":\"item\"}\n", status: http.StatusOK, wantStatus: http.StatusOK},
		{name: "sniffed json", method: http.MethodGet, rel: "/Items/item", body: `{"Id":"item"}`, wantBody: "{\"Id\":\"item\"}\n", status: http.StatusOK, wantStatus: http.StatusOK},
		{name: "playlist HEAD", method: http.MethodHead, rel: "/Videos/item/master.m3u8", contentType: "application/octet-stream", status: http.StatusPartialContent, wantStatus: http.StatusOK},
		{name: "playlist missing", method: http.MethodGet, rel: "/Videos/item/master.m3u8", contentType: "text/plain", body: "playlist missing\n", wantBody: "playlist missing\n", status: http.StatusNotFound, wantStatus: http.StatusNotFound},
		{name: "playlist range error", method: http.MethodGet, rel: "/Videos/item/master.m3u8", contentType: "application/vnd.apple.mpegurl", body: "range unavailable\n", wantBody: "range unavailable\n", status: http.StatusRequestedRangeNotSatisfiable, wantStatus: http.StatusRequestedRangeNotSatisfiable},
		{name: "local sessions", method: http.MethodGet, rel: "/Sessions", contentType: "application/json", body: `[]`, wantBody: "[]\n", status: http.StatusOK, wantStatus: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newLifecycleTestServer(t, lifecycleRoundTripper(func(req *http.Request) (*http.Response, error) {
				for _, name := range conditionalRequestHeaders {
					if got := req.Header.Get(name); got != "" {
						t.Errorf("forwarded %s = %q", name, got)
					}
				}
				resp := lifecycleResponse(test.status, test.contentType, io.NopCloser(strings.NewReader(test.body)))
				for name, value := range map[string]string{
					"ETag": `"upstream"`, "Last-Modified": "Wed, 21 Oct 2015 07:28:00 GMT", "Digest": "sha-256=sample", "Content-MD5": "sample",
					"Accept-Ranges": "bytes", "Cache-Control": "public, max-age=300", "Vary": "Accept",
					"Server": "fixture", "Strict-Transport-Security": "max-age=60", "Alt-Svc": `h3=":443"`, "Set-Cookie": "fixture=1",
					"Connection": "Content-Language", "Content-Language": "en",
				} {
					resp.Header.Set(name, value)
				}
				if test.method == http.MethodHead {
					resp.Body, resp.ContentLength = panicReadCloser{}, 10
					resp.Header.Set("Content-Range", "bytes 0-9/100")
				}
				return resp, nil
			}))
			req := httptest.NewRequest(test.method, "http://gateway.test/emby"+test.rel, nil)
			req.Header.Set("X-Emby-Token", "gateway-token")
			for _, name := range conditionalRequestHeaders {
				req.Header.Set(name, `"cached"`)
			}
			writer := httptest.NewRecorder()
			server.ServeHTTP(writer, req)
			if writer.Code != test.wantStatus || writer.Body.String() != test.wantBody {
				t.Fatalf("status/body = %d/%q, want %d/%q", writer.Code, writer.Body.String(), test.wantStatus, test.wantBody)
			}
			header := writer.Result().Header
			assertPersonalizedHeaders(t, header, "X-Emby-Token")
			for _, name := range []string{"ETag", "Last-Modified", "Digest", "Content-MD5", "Accept-Ranges", "Content-Range", "Server", "Strict-Transport-Security", "Alt-Svc", "Set-Cookie", "Connection", "Content-Language"} {
				if got := header.Get(name); got != "" {
					t.Errorf("%s = %q, want empty", name, got)
				}
			}
			if test.rel != "/Sessions" && !headerHasToken(header, "Vary", "Accept") {
				t.Error("upstream Vary token was lost")
			}
		})
	}
}

func TestProxyAmbiguousMediaAndPlaylistErrorsUseBoundedRewriting(t *testing.T) {
	t.Parallel()
	const fixture = `{"Id":"item"}`
	encoded := gzipFixture(t, fixture)
	for _, test := range []struct {
		name, rel, contentType string
		status                 int
	}{
		{name: "video", rel: "/Videos/item/stream", status: http.StatusForbidden},
		{name: "audio", rel: "/Audio/item/stream", status: http.StatusNotFound},
		{name: "download", rel: "/Items/item/Download", status: http.StatusInternalServerError},
		{name: "binary playlist error", rel: "/Videos/item/main.m3u8", contentType: "application/octet-stream", status: http.StatusNotFound},
		{name: "video playlist error", rel: "/Videos/item/main.m3u8", contentType: "video/mp4", status: http.StatusInternalServerError},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := newLifecycleCloseBody(encoded, nil)
			server := newLifecycleTestServer(t, lifecycleRoundTripper(func(req *http.Request) (*http.Response, error) {
				resp := lifecycleResponse(test.status, test.contentType, body)
				resp.Header.Set("Content-Encoding", "gzip")
				resp.Header.Set("ETag", `"fixture"`)
				return resp, nil
			}))
			req := lifecycleGatewayRequest("/emby" + test.rel)
			req.Header.Set("X-Emby-Token", "gateway-token")
			req.Header.Set("Range", "bytes=0-3")
			writer := httptest.NewRecorder()
			server.ServeHTTP(writer, req)
			if writer.Code != test.status || writer.Body.String() != fixture+"\n" || body.closeCount() != 1 {
				t.Fatalf("status = %d, body matches fixture = %v, closes = %d", writer.Code, writer.Body.String() == fixture+"\n", body.closeCount())
			}
			assertPersonalizedHeaders(t, writer.Header(), "X-Emby-Token")
			if writer.Header().Get("Content-Encoding") != "" || writer.Header().Get("ETag") != "" {
				t.Error("response retained upstream representation headers")
			}
		})
	}
}

func TestProxyPreservesWritePreconditions(t *testing.T) {
	t.Parallel()
	preconditions := map[string]string{
		"If-Match": `"fixture"`, "If-None-Match": `"cached"`,
		"If-Unmodified-Since": "Wed, 21 Oct 2015 07:28:00 GMT",
		"If-Modified-Since":   "Tue, 20 Oct 2015 07:28:00 GMT",
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			server := newLifecycleTestServer(t, lifecycleRoundTripper(func(req *http.Request) (*http.Response, error) {
				for name, want := range preconditions {
					if got := req.Header.Get(name); got != want {
						t.Errorf("upstream %s = %q, want %q", name, got, want)
					}
				}
				return lifecycleResponse(http.StatusPreconditionFailed, "text/plain", http.NoBody), nil
			}))
			req := httptest.NewRequest(method, "http://gateway.test/emby/Items/item", nil)
			req.Header.Set("X-Emby-Token", "gateway-token")
			for name, value := range preconditions {
				req.Header.Set(name, value)
			}
			writer := httptest.NewRecorder()
			server.ServeHTTP(writer, req)
			if writer.Code != http.StatusPreconditionFailed {
				t.Errorf("status = %d, want %d", writer.Code, http.StatusPreconditionFailed)
			}
		})
	}
}

func TestProxyMultipartRangePolicy(t *testing.T) {
	t.Parallel()
	const multipartType = "multipart/byteranges; boundary=fixture"
	const multipartBody = "--fixture\r\nContent-Type: application/octet-stream\r\nContent-Range: bytes 0-1/8\r\n\r\nab\r\n" +
		"--fixture\r\nContent-Type: application/octet-stream\r\nContent-Range: bytes 4-5/8\r\n\r\nef\r\n--fixture--\r\n"
	const byteRange = "bytes=0-1,4-5"
	const tag = `"fixture"`
	for _, test := range []struct {
		name, rel, method, wholeType, wholeBody, wantBody string
		wantStatus, wantCalls                             int
		upstreamPlaylist                                  bool
	}{
		{name: "API", rel: "/Items/item", method: http.MethodGet, wholeType: "application/json", wholeBody: `{"Id":"item"}`, wantBody: "{\"Id\":\"item\"}\n", wantStatus: http.StatusOK, wantCalls: 2},
		{name: "playlist", rel: "/Videos/item/main.m3u8", method: http.MethodGet, wholeType: "application/vnd.apple.mpegurl", wholeBody: "#EXTM3U\n", wantBody: "#EXTM3U\n", wantStatus: http.StatusOK, wantCalls: 2},
		{name: "redirected playlist", rel: "/Videos/item/stream", method: http.MethodGet, wholeType: "text/plain", wholeBody: "#EXTM3U\n", wantBody: "#EXTM3U\n", wantStatus: http.StatusOK, wantCalls: 2, upstreamPlaylist: true},
		{name: "persistent multipart", rel: "/Items/item", method: http.MethodGet, wantBody: "response read failed\n", wantStatus: http.StatusBadGateway, wantCalls: 2},
		{name: "HEAD", rel: "/Items/item", method: http.MethodHead, wantStatus: http.StatusOK, wantCalls: 1},
		{name: "media", rel: "/Videos/item/stream", method: http.MethodGet, wantBody: multipartBody, wantStatus: http.StatusPartialContent, wantCalls: 1},
		{name: "image", rel: "/Items/item/Images/Primary", method: http.MethodGet, wantBody: multipartBody, wantStatus: http.StatusPartialContent, wantCalls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var bodies []*lifecycleCloseBody
			server := newLifecycleTestServer(t, lifecycleRoundTripper(func(req *http.Request) (*http.Response, error) {
				status, contentType, data := http.StatusPartialContent, multipartType, multipartBody
				if len(bodies) == 0 {
					if req.Header.Get("Range") != byteRange {
						t.Error("initial request did not forward Range")
					}
				} else {
					for _, name := range append(conditionalRequestHeaders[:], "Range") {
						if req.Header.Get(name) != "" {
							t.Errorf("whole fetch forwarded %s", name)
						}
					}
					if test.wholeType != "" {
						status, contentType, data = http.StatusOK, test.wholeType, test.wholeBody
					}
				}
				body := newLifecycleCloseBody(data, nil)
				if test.method == http.MethodHead {
					body.Reader = panicReadCloser{}
				}
				bodies = append(bodies, body)
				resp := lifecycleResponse(status, contentType, body)
				resp.Header.Set("ETag", tag)
				resp.Header.Set("Accept-Ranges", "bytes")
				if len(bodies) > 1 && status == http.StatusPartialContent {
					resp.Header.Set("Content-Range", "bytes 0-3/4")
				}
				if test.upstreamPlaylist {
					resp.Request = httptest.NewRequest(req.Method, "http://backend.test/emby/Videos/item/main.m3u8", nil)
				}
				return resp, nil
			}))
			req := httptest.NewRequest(test.method, "http://gateway.test/emby"+test.rel, nil)
			req.Header.Set("X-Emby-Token", "gateway-token")
			req.Header.Set("Range", byteRange)
			req.Header.Set("If-Range", tag)
			req.Header.Set("If-None-Match", tag)
			writer := httptest.NewRecorder()
			server.ServeHTTP(writer, req)
			if writer.Code != test.wantStatus || writer.Body.String() != test.wantBody || len(bodies) != test.wantCalls {
				t.Fatalf("status = %d, body matches fixture = %v, upstream calls = %d", writer.Code, writer.Body.String() == test.wantBody, len(bodies))
			}
			for index, body := range bodies {
				if body.closeCount() != 1 {
					t.Errorf("attempt %d body closed %d times", index+1, body.closeCount())
				}
			}
			header := writer.Header()
			if test.wantStatus == http.StatusPartialContent {
				if header.Get("Content-Type") != multipartType || header.Get("Accept-Ranges") != "bytes" || header.Get("ETag") != tag {
					t.Error("multipart resource lost upstream representation headers")
				}
			} else {
				for _, name := range []string{"ETag", "Accept-Ranges", "Content-Range"} {
					if header.Get(name) != "" {
						t.Errorf("rewritten response retained %s", name)
					}
				}
			}
		})
	}
}

func TestProxyResourceValidatorsAndPartialRanges(t *testing.T) {
	t.Parallel()
	const modified = "Wed, 21 Oct 2015 07:28:00 GMT"
	const tag = `"resource"`
	for _, test := range []struct {
		rel, contentType string
		status           int
		scrubbed         bool
	}{
		{rel: "/Audio/item/stream", status: http.StatusPartialContent},
		{rel: "/Items/item/Download", status: http.StatusPartialContent},
		{rel: "/Items/item/Images/Primary", contentType: "image/jpeg", status: http.StatusPartialContent},
		{rel: "/Items/item/Images/Primary", status: http.StatusNotModified},
		{rel: "/Videos/item/stream", status: http.StatusNotModified},
		{rel: "/Videos/item/stream", contentType: "video/mp4", status: http.StatusRequestedRangeNotSatisfiable},
		{rel: "/Videos/item/stream", contentType: "text/plain", status: http.StatusRequestedRangeNotSatisfiable, scrubbed: true},
	} {
		t.Run(test.rel+"/"+http.StatusText(test.status)+"/"+test.contentType, func(t *testing.T) {
			wantBody, wantRange, requestRange := "", "", ""
			switch test.status {
			case http.StatusPartialContent:
				wantBody, wantRange, requestRange = "data", "bytes 0-3/10", "bytes=0-3"
			case http.StatusRequestedRangeNotSatisfiable:
				wantBody, wantRange, requestRange = "range unavailable\n", "bytes */10", "bytes=20-"
			}
			server := newLifecycleTestServer(t, lifecycleRoundTripper(func(req *http.Request) (*http.Response, error) {
				if test.status == http.StatusNotModified && (req.Header.Get("If-None-Match") != tag || req.Header.Get("If-Modified-Since") != modified) {
					t.Errorf("resource conditionals = %v", req.Header)
				}
				resp := lifecycleResponse(test.status, test.contentType, io.NopCloser(strings.NewReader(wantBody)))
				resp.Header.Set("ETag", tag)
				resp.Header.Set("Last-Modified", modified)
				if wantRange != "" {
					if req.Header.Get("Range") != requestRange || req.Header.Get("If-Range") != tag {
						t.Errorf("range conditionals = %v", req.Header)
					}
					resp.Header.Set("Content-Range", wantRange)
				}
				return resp, nil
			}))
			req := lifecycleGatewayRequest("/emby" + test.rel + "?api_key=gateway-token")
			if test.status == http.StatusNotModified {
				req.Header.Set("If-None-Match", tag)
				req.Header.Set("If-Modified-Since", modified)
			} else {
				req.Header.Set("Range", requestRange)
				req.Header.Set("If-Range", tag)
			}
			writer := httptest.NewRecorder()
			server.ServeHTTP(writer, req)
			header := writer.Result().Header
			wantTag, wantModified := tag, modified
			if test.scrubbed {
				wantTag, wantModified = "", ""
				assertPersonalizedHeaders(t, header, "Cookie")
			}
			if writer.Code != test.status || writer.Body.String() != wantBody || header.Get("Content-Range") != wantRange ||
				header.Get("ETag") != wantTag || header.Get("Last-Modified") != wantModified {
				t.Fatalf("status/body/headers = %d/%q/%v", writer.Code, writer.Body.String(), header)
			}
		})
	}
}

func TestProxyScrubbedUnsatisfiedContentRange(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, connection string
		values, want     []string
	}{
		{name: "empty media", values: []string{"bytes */0"}, want: []string{"bytes */0"}},
		{name: "mixed-case unit", values: []string{"Bytes */10"}, want: []string{"Bytes */10"}},
		{name: "non-ASCII unit", values: []string{"byteſ */10"}},
		{name: "satisfied range", values: []string{"bytes 0-3/10"}},
		{name: "empty length", values: []string{"bytes */"}},
		{name: "negative length", values: []string{"bytes */-1"}},
		{name: "signed length", values: []string{"bytes */+1"}},
		{name: "non-ASCII digits", values: []string{"bytes */١"}},
		{name: "joined values", values: []string{"bytes */10, bytes */10"}},
		{name: "duplicate values", values: []string{"bytes */10", "bytes */10"}},
		{name: "connection nomination", values: []string{"bytes */10"}, connection: "keep-alive, cOnTeNt-RaNgE"},
	} {
		t.Run(test.name, func(t *testing.T) {
			const body = "fixture range unavailable\n"
			server := newLifecycleTestServer(t, lifecycleRoundTripper(func(req *http.Request) (*http.Response, error) {
				resp := lifecycleResponse(http.StatusRequestedRangeNotSatisfiable, "text/plain", io.NopCloser(strings.NewReader(body)))
				for _, value := range test.values {
					resp.Header.Add("Content-Range", value)
				}
				for name, value := range map[string]string{
					"Connection": test.connection, "ETag": `"fixture"`, "Last-Modified": "Wed, 21 Oct 2015 07:28:00 GMT",
					"Accept-Ranges": "bytes", "Digest": "sha-256=fixture", "Content-MD5": "fixture", "Content-Encoding": "identity",
				} {
					resp.Header.Set(name, value)
				}
				return resp, nil
			}))
			req := lifecycleGatewayRequest("/emby/Videos/item/stream")
			req.Header.Set("X-Emby-Token", "gateway-token")
			req.Header.Set("Range", "bytes=20-")
			writer := httptest.NewRecorder()
			server.ServeHTTP(writer, req)
			if writer.Code != http.StatusRequestedRangeNotSatisfiable || writer.Body.String() != body {
				t.Fatalf("status = %d, body matches fixture = %v", writer.Code, writer.Body.String() == body)
			}
			header := writer.Header()
			if got := header.Values("Content-Range"); !slices.Equal(got, test.want) {
				t.Errorf("Content-Range = %q, want %q", got, test.want)
			}
			for _, name := range []string{"ETag", "Last-Modified", "Digest", "Content-MD5", "Accept-Ranges", "Content-Encoding"} {
				if header.Get(name) != "" {
					t.Errorf("scrubbed response retained %s", name)
				}
			}
			assertPersonalizedHeaders(t, header, "Cookie")
			assertPersonalizedHeaders(t, header, "Authorization")
		})
	}
}

func TestProxyRewrittenResponseEncodings(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, encoding, contentType, body, want string
		uncompressed                            bool
	}{
		{name: "identity json", encoding: "identity", contentType: "application/json", body: `{"Id":"item"}`, want: "{\"Id\":\"item\"}\n"},
		{name: "gzip json", encoding: "gzip", contentType: "application/json", body: gzipFixture(t, `{"Id":"item"}`), want: "{\"Id\":\"item\"}\n"},
		{name: "gzip sniffed bytes", encoding: "gzip", body: gzipFixture(t, "media fixture"), want: "media fixture"},
		{name: "transport decoded bytes", contentType: "video/mp4", body: "media fixture", want: "media fixture", uncompressed: true},
		{name: "unsupported encoding", encoding: "br", contentType: "application/json", body: "encoded fixture", want: "response read failed\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := newLifecycleCloseBody(test.body, nil)
			server := newLifecycleTestServer(t, lifecycleRoundTripper(func(req *http.Request) (*http.Response, error) {
				if got := req.Header.Get("Accept-Encoding"); got != "" {
					t.Errorf("client Accept-Encoding was forwarded: %q", got)
				}
				resp := lifecycleResponse(http.StatusOK, test.contentType, body)
				resp.Header.Set("ETag", `"upstream"`)
				if test.uncompressed {
					resp.Uncompressed = true
				} else {
					resp.Header.Set("Content-Encoding", test.encoding)
					resp.ContentLength = int64(len(test.body))
				}
				return resp, nil
			}))
			writer := httptest.NewRecorder()
			req := lifecycleGatewayRequest("/emby/Items/item?api_key=gateway-token")
			req.Header.Set("Accept-Encoding", "br")
			server.ServeHTTP(writer, req)
			wantStatus := http.StatusOK
			if test.encoding == "br" {
				wantStatus = http.StatusBadGateway
			}
			if writer.Code != wantStatus || writer.Body.String() != test.want || body.closeCount() != 1 {
				t.Fatalf("status/body/closes = %d/%q/%d", writer.Code, writer.Body.String(), body.closeCount())
			}
			for _, name := range []string{"Content-Encoding", "ETag"} {
				if got := writer.Header().Get(name); got != "" {
					t.Errorf("%s = %q, want empty", name, got)
				}
			}
		})
	}
}

func assertPersonalizedHeaders(t *testing.T, header http.Header, credential string) {
	t.Helper()
	if header.Get("Cache-Control") != "private, no-store" || !headerHasToken(header, "Vary", credential) {
		t.Fatalf("cache/vary = %q/%q", header.Get("Cache-Control"), header.Get("Vary"))
	}
}

func gzipFixture(t *testing.T, data string) string {
	t.Helper()
	var body strings.Builder
	writer := gzip.NewWriter(&body)
	if _, err := io.WriteString(writer, data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return body.String()
}

func (s *Server) testExchange(w http.ResponseWriter, r *http.Request, rel string, session *domain.Session) *proxyExchange {
	return &proxyExchange{server: s, w: w, r: r, route: resolveRoute(r, rel, rel), session: session}
}

func (s *Server) writeProxyResponseWithSnapshot(w http.ResponseWriter, r *http.Request, rel string, resp *http.Response, session *domain.Session, upstream upstreamRequestSnapshot, gatewayToken, publicGatewayBase string) {
	ex := s.testExchange(w, r, rel, session)
	ex.route.cookieRoute = resourceRouteNone
	ex.upstream, ex.clientToken, ex.publicBase = upstream, gatewayToken, publicGatewayBase
	ex.mediaGeneration = s.mediaGate.generation.Load()
	s.writeProxyResponse(ex, resp, classifyProxyResponse(r, rel, resp))
}
