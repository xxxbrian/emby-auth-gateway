package gateway

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
			for _, name := range []string{"ETag", "Last-Modified", "Digest", "Content-MD5", "Accept-Ranges", "Content-Range", "Content-Length", "Server", "Strict-Transport-Security", "Alt-Svc", "Set-Cookie", "Connection", "Content-Language"} {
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
				wantRange, wantTag, wantModified = "", "", ""
				assertPersonalizedHeaders(t, header, "Cookie")
			}
			if writer.Code != test.status || writer.Body.String() != wantBody || header.Get("Content-Range") != wantRange ||
				header.Get("ETag") != wantTag || header.Get("Last-Modified") != wantModified {
				t.Fatalf("status/body/headers = %d/%q/%v", writer.Code, writer.Body.String(), header)
			}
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
			for _, name := range []string{"Content-Encoding", "Content-Length", "ETag"} {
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

func (s *Server) writeProxyResponseWithSnapshot(w http.ResponseWriter, r *http.Request, rel string, resp *http.Response, session *Session, upstream upstreamRequestSnapshot, gatewayToken, publicGatewayBase string) {
	s.writeProxyResponse(w, r, rel, resp, classifyProxyResponse(r, rel, resp), session, upstream, gatewayToken, publicGatewayBase)
}
