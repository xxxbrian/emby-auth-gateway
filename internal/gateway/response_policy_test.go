package gateway

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestClassifyProxyResponseConsistency(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		method      string
		rel         string
		status      int
		contentType string
		reqRange    string
		respRange   string
		want        proxyResponseKind
	}{
		{name: "json 200", method: http.MethodGet, rel: "/Items/1", status: http.StatusOK, contentType: "application/json", want: proxyResponseJSON},
		{name: "json head 206", method: http.MethodHead, rel: "/Items/1", status: http.StatusPartialContent, contentType: "application/json", want: proxyResponseJSON},
		{name: "m3u8 content type 200", method: http.MethodGet, rel: "/Videos/1/master.m3u8", status: http.StatusOK, contentType: "application/vnd.apple.mpegurl", want: proxyResponseM3U8},
		{name: "m3u8 path 206 head", method: http.MethodHead, rel: "/Videos/1/master.m3u8", status: http.StatusPartialContent, contentType: "application/octet-stream", want: proxyResponseM3U8},
		{name: "m3u8 path 404 text is not playlist", method: http.MethodGet, rel: "/Videos/1/master.m3u8", status: http.StatusNotFound, contentType: "text/plain", want: proxyResponseScrubbedText},
		{name: "m3u8 path 404 json", method: http.MethodGet, rel: "/Videos/1/master.m3u8", status: http.StatusNotFound, contentType: "application/json", want: proxyResponseJSON},
		{name: "audio missing content type ranged", method: http.MethodGet, rel: "/Audio/1/stream", status: http.StatusPartialContent, reqRange: "bytes=0-10", respRange: "bytes 0-10/100", want: proxyResponseMedia},
		{name: "download missing content type ranged", method: http.MethodGet, rel: "/Items/1/Download", status: http.StatusPartialContent, reqRange: "bytes=0-10", respRange: "bytes 0-10/100", want: proxyResponseMedia},
		{name: "video missing content type 200 sniff", method: http.MethodGet, rel: "/Videos/1/stream", status: http.StatusOK, want: proxyResponseSniff},
		{name: "generic empty content type 200 sniff", method: http.MethodGet, rel: "/Items/1", status: http.StatusOK, want: proxyResponseSniff},
		{name: "image 200", method: http.MethodGet, rel: "/Items/1/Images/Primary", status: http.StatusOK, contentType: "image/jpeg", want: proxyResponseImage},
		{name: "media 304 preserves media class", method: http.MethodGet, rel: "/Videos/1/stream", status: http.StatusNotModified, want: proxyResponseMedia},
		{name: "image 304 preserves image class", method: http.MethodGet, rel: "/Items/1/Images/Primary", status: http.StatusNotModified, want: proxyResponseImage},
		{name: "plain text scrubbed", method: http.MethodGet, rel: "/System/Logs", status: http.StatusOK, contentType: "text/plain", want: proxyResponseScrubbedText},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "http://gateway.test/emby"+tt.rel, nil)
			if tt.reqRange != "" {
				req.Header.Set("Range", tt.reqRange)
			}
			resp := &http.Response{
				StatusCode: tt.status,
				Header:     http.Header{},
				Request:    req,
			}
			if tt.contentType != "" {
				resp.Header.Set("Content-Type", tt.contentType)
			}
			if tt.respRange != "" {
				resp.Header.Set("Content-Range", tt.respRange)
			}
			if got := classifyProxyResponse(req, tt.rel, resp); got != tt.want {
				t.Fatalf("classifyProxyResponse = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestHeadM3U8DropsUpstreamPartialRangeAndValidators(t *testing.T) {
	t.Parallel()
	server := NewServer(Config{GatewayBasePath: "/emby"}, NewMemoryStore())
	req := httptest.NewRequest(http.MethodHead, "http://gateway.test/emby/Videos/1/master.m3u8", nil)
	req.Header.Set("X-Emby-Token", "gateway-token")
	resp := &http.Response{
		StatusCode: http.StatusPartialContent,
		Header: http.Header{
			"Content-Type":  {"application/octet-stream"},
			"Content-Range": {"bytes 0-9/100"},
			"Accept-Ranges": {"bytes"},
			"ETag":          {`"upstream-etag"`},
			"Cache-Control": {"public, max-age=60"},
		},
		Body:          panicReadCloser{},
		ContentLength: 10,
		Request:       req,
	}
	w := httptest.NewRecorder()
	server.writeProxyResponseWithSnapshot(w, req, "/Videos/1/master.m3u8", resp, testSession(), upstreamRequestSnapshot{}, "gateway-token", "http://gateway.test/emby")
	if w.Code != http.StatusOK {
		t.Fatalf("HEAD .m3u8 status = %d, want 200", w.Code)
	}
	for _, forbidden := range []string{"Content-Range", "Accept-Ranges", "Content-Length", "ETag"} {
		if got := w.Header().Get(forbidden); got != "" {
			t.Fatalf("HEAD .m3u8 %s = %q, want empty", forbidden, got)
		}
	}
	if w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("HEAD .m3u8 Cache-Control = %q", w.Header().Get("Cache-Control"))
	}
}

func TestSniffedMissingContentTypeJSONDropsRangeAndValidators(t *testing.T) {
	t.Parallel()
	server := NewServer(Config{GatewayBasePath: "/emby", GatewayServerID: "gateway-server"}, NewMemoryStore())
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/emby/Items/1", nil)
	req.Header.Set("X-Emby-Token", "gateway-token")
	body := `{"Id":"1","ServerId":"backend-server"}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Accept-Ranges":             {"bytes"},
			"ETag":                      {`"raw-etag"`},
			"Last-Modified":             {"Wed, 21 Oct 2015 07:28:00 GMT"},
			"Cache-Control":             {"public, max-age=60"},
			"Strict-Transport-Security": {"max-age=31536000"},
		},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}
	w := httptest.NewRecorder()
	server.writeProxyResponseWithSnapshot(w, req, "/Items/1", resp, testSession(), upstreamRequestSnapshot{serverID: "backend-server"}, "gateway-token", "http://gateway.test/emby")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "gateway-server") {
		t.Fatalf("sniffed JSON = %d %s", w.Code, w.Body.String())
	}
	for _, forbidden := range []string{"Accept-Ranges", "ETag", "Last-Modified", "Strict-Transport-Security"} {
		if got := w.Header().Get(forbidden); got != "" {
			t.Fatalf("sniffed JSON %s = %q, want empty", forbidden, got)
		}
	}
	if w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("sniffed JSON Cache-Control = %q", w.Header().Get("Cache-Control"))
	}
}

func TestRangeRefetchAfterTokenRefreshUsesRefreshedSnapshot(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var seenQueries []string
	var viewCalls int
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users/backend-user/Views":
			mu.Lock()
			viewCalls++
			call := viewCalls
			seenQueries = append(seenQueries, r.URL.RawQuery+"|range="+r.Header.Get("Range"))
			mu.Unlock()
			switch call {
			case 1:
				w.WriteHeader(http.StatusUnauthorized)
			case 2:
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Range", "bytes 0-9/50")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, `{"Items":[`)
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"Items":[{"ServerId":"backend-server"}]}`)
			}
		case "/emby/System/Info":
			w.WriteHeader(http.StatusUnauthorized)
		case "/emby/Users/AuthenticateByName":
			writeTestJSON(w, map[string]any{"AccessToken": "refreshed-token", "ServerId": "backend-server", "User": map[string]any{"Id": "backend-user", "Name": "shared"}})
		case "/emby/Sessions/Logout":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()

	store := testStore(backend.URL + "/emby")
	source := store.UpstreamSources["source"]
	source.BackendToken, source.BackendUserID = "stale-token", "backend-user"
	store.UpstreamSources["source"] = source
	store.Sessions[HashToken("gateway-token")] = testSession()
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby", GatewayServerID: "gateway-server"}, store))
	defer gw.Close()

	req := mustRequest(t, http.MethodGet, gw.URL+"/emby/Users/gateway-user/Views?api_key=gateway-token", nil)
	req.Header.Set("Range", "bytes=0-9")
	resp := do(t, req)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "gateway-server") {
		t.Fatalf("refetch after refresh = %d %s", resp.StatusCode, body)
	}
	mu.Lock()
	got := append([]string(nil), seenQueries...)
	mu.Unlock()
	if len(got) != 3 || !strings.Contains(got[2], "api_key=refreshed-token") || !strings.HasSuffix(got[2], "|range=") {
		t.Fatalf("refetch queries = %#v, want third call with refreshed-token and no Range", got)
	}
}

func TestRewrittenJSONStripsValidatorsOriginHeadersAndSetsPrivateCache(t *testing.T) {
	t.Parallel()
	var seenConditional http.Header
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenConditional = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"upstream-etag"`)
		w.Header().Set("Last-Modified", "Wed, 21 Oct 2015 07:28:00 GMT")
		w.Header().Set("Content-MD5", "1B2M2Y8AsgTpgAmY7PhCfg==")
		w.Header().Set("Digest", "sha-256=deadbeef")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		w.Header().Set("Alt-Svc", `h3=":443"`)
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Server", "Upstream-Kestrel")
		w.Header().Set("Set-Cookie", "upstream=1")
		w.Header().Set("Connection", "X-Custom-Hop")
		w.Header().Set("X-Custom-Hop", "drop-me")
		_, _ = io.WriteString(w, `{"Id":"item-1","ServerId":"backend-server"}`)
	}))
	defer backend.Close()

	store := NewMemoryStore()
	configureTestUpstream(store, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby", GatewayServerID: "gateway-server"}, store))
	defer gw.Close()

	req := mustRequest(t, http.MethodGet, gw.URL+"/emby/Users/gateway-user/Items/item-1", nil)
	req.Header.Set("X-Emby-Token", "gateway-token")
	req.Header.Set("If-None-Match", `"upstream-etag"`)
	req.Header.Set("If-Modified-Since", "Wed, 21 Oct 2015 07:28:00 GMT")
	req.Header.Set("Connection", "X-Client-Hop")
	req.Header.Set("X-Client-Hop", "strip-me")
	resp := do(t, req)
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if seenConditional.Get("If-None-Match") != "" || seenConditional.Get("If-Modified-Since") != "" {
		t.Fatalf("conditional headers forwarded on rewritten API route: %#v", seenConditional)
	}
	if seenConditional.Get("X-Client-Hop") != "" {
		t.Fatalf("Connection-nominated request header forwarded: %q", seenConditional.Get("X-Client-Hop"))
	}
	for _, forbidden := range []string{
		"ETag", "Last-Modified", "Content-MD5", "Digest",
		"Strict-Transport-Security", "Alt-Svc", "Access-Control-Allow-Origin",
		"Server", "Set-Cookie", "X-Custom-Hop", "Accept-Ranges", "Content-Range",
	} {
		if got := resp.Header.Get(forbidden); got != "" {
			t.Fatalf("%s = %q, want empty", forbidden, got)
		}
	}
	if got := resp.Header.Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want private, no-store", got)
	}
	if got := resp.Header.Get("Vary"); !strings.Contains(got, "X-Emby-Token") {
		t.Fatalf("Vary = %q, want X-Emby-Token", got)
	}
}

func TestProxyRewrittenRange416RefetchesWholeAndM3U8ErrorsStayText(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var viewRanges []string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users/backend-user/Views":
			mu.Lock()
			viewRanges = append(viewRanges, r.Header.Get("Range"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.Header.Get("Range") != "" {
				w.Header().Set("Content-Range", "bytes */10")
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			_, _ = io.WriteString(w, `{"Items":[{"ServerId":"backend-server"}]}`)
		case "/emby/Videos/v1/master.m3u8":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "playlist missing for backend-token")
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()

	store := NewMemoryStore()
	configureTestUpstream(store, backend.URL+"/emby")
	store.Sessions[HashToken("gateway-token")] = testSession()
	gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby", GatewayServerID: "gateway-server"}, store))
	defer gw.Close()

	req := mustRequest(t, http.MethodGet, gw.URL+"/emby/Users/gateway-user/Views?api_key=gateway-token", nil)
	req.Header.Set("Range", "bytes=99999-")
	resp := do(t, req)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "gateway-server") {
		t.Fatalf("416 refetch = %d %s", resp.StatusCode, body)
	}
	mu.Lock()
	gotRanges := append([]string(nil), viewRanges...)
	mu.Unlock()
	if len(gotRanges) != 2 || gotRanges[0] != "bytes=99999-" || gotRanges[1] != "" {
		t.Fatalf("view ranges = %q, want ranged then whole", gotRanges)
	}

	errResp := do(t, mustRequest(t, http.MethodGet, gw.URL+"/emby/Videos/v1/master.m3u8?api_key=gateway-token", nil))
	errBody, _ := io.ReadAll(errResp.Body)
	_ = errResp.Body.Close()
	if errResp.StatusCode != http.StatusNotFound || strings.Contains(string(errBody), "backend-token") || strings.Contains(string(errBody), "/emby/Videos/") {
		t.Fatalf("m3u8 404 = %d %q", errResp.StatusCode, errBody)
	}
}

func TestRewrittenResponseDecodesGzipAndRejectsUnsupportedEncoding(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = gz.Write([]byte(`{"ServerId":"backend-server","Token":"backend-token"}`))
	_ = gz.Close()

	for _, tc := range []struct {
		name       string
		encoding   string
		body       []byte
		wantStatus int
	}{
		{name: "unnegotiated gzip decoded and rewritten", encoding: "gzip", body: buf.Bytes(), wantStatus: http.StatusOK},
		{name: "unsupported encoding fails closed", encoding: "br", body: []byte("opaque-backend-token"), wantStatus: http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := NewServer(Config{GatewayBasePath: "/emby", GatewayServerID: "gateway-server"}, NewMemoryStore())
			req := httptest.NewRequest(http.MethodGet, "http://gateway.test/emby/Items/1", nil)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type":     {"application/json"},
					"Content-Encoding": {tc.encoding},
					"ETag":             {`"tag"`},
				},
				Body:          io.NopCloser(bytes.NewReader(tc.body)),
				ContentLength: int64(len(tc.body)),
				Request:       req,
			}
			w := httptest.NewRecorder()
			upstream := upstreamRequestSnapshot{token: "backend-token", serverID: "backend-server", userID: "backend-user"}
			server.writeProxyResponseWithSnapshot(w, req, "/Items/1", resp, testSession(), upstream, "gateway-token", "http://gateway.test/emby")
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.wantStatus, w.Body.String())
			}
			if w.Header().Get("Content-Encoding") != "" || w.Header().Get("ETag") != "" {
				t.Fatalf("unexpected headers: %#v", w.Header())
			}
			if strings.Contains(w.Body.String(), "backend-token") {
				t.Fatalf("response exposed backend token: %q", w.Body.String())
			}
			if tc.wantStatus == http.StatusOK && !strings.Contains(w.Body.String(), "gateway-server") {
				t.Fatalf("decoded JSON not rewritten: %s", w.Body.String())
			}
		})
	}
}

func TestAudioAndDownloadMissingContentTypeKeepRange(t *testing.T) {
	t.Parallel()
	for _, rel := range []string{"/Audio/a1/stream", "/Items/d1/Download"} {
		t.Run(rel, func(t *testing.T) {
			var hits int
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				w.Header()["Content-Type"] = nil
				w.Header().Set("Content-Range", "bytes 0-3/10")
				w.Header().Set("Accept-Ranges", "bytes")
				w.Header().Set("ETag", `"media-etag"`)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte("abcd"))
			}))
			defer backend.Close()

			store := NewMemoryStore()
			configureTestUpstream(store, backend.URL+"/emby")
			store.Sessions[HashToken("gateway-token")] = testSession()
			gw := httptest.NewServer(NewServer(Config{GatewayBasePath: "/emby"}, store))
			defer gw.Close()

			req := mustRequest(t, http.MethodGet, gw.URL+"/emby"+rel+"?api_key=gateway-token", nil)
			req.Header.Set("Range", "bytes=0-3")
			resp := do(t, req)
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			if resp.StatusCode != http.StatusPartialContent || string(body) != "abcd" || hits != 1 {
				t.Fatalf("status/body/hits = %d/%q/%d", resp.StatusCode, body, hits)
			}
			if resp.Header.Get("Content-Range") != "bytes 0-3/10" || resp.Header.Get("ETag") != `"media-etag"` {
				t.Fatalf("headers = %#v", resp.Header)
			}
		})
	}
}

func TestFetchBackendJSONStripsConditionalHeaders(t *testing.T) {
	t.Parallel()
	var seen http.Header
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Items":[],"TotalRecordCount":0}`)
	}))
	defer backend.Close()

	store := NewMemoryStore()
	configureTestUpstream(store, backend.URL+"/emby")
	s := NewServer(Config{GatewayBasePath: "/emby"}, store)
	req := httptest.NewRequest(http.MethodGet, "http://gateway.test/emby/Users/gateway-user/Items", nil)
	req.Header.Set("If-None-Match", `"old-etag"`)
	req.Header.Set("If-Modified-Since", time.Now().UTC().Format(http.TimeFormat))
	req.Header.Set("Range", "bytes=0-10")

	_, status, _, err := s.fetchBackendJSON(t.Context(), req, "/Users/gateway-user/Items", "", testSession(), "gateway-token")
	if err != nil || status != http.StatusOK {
		t.Fatalf("fetchBackendJSON = %d, %v", status, err)
	}
	for _, name := range []string{"If-None-Match", "If-Modified-Since", "Range", "If-Range"} {
		if got := seen.Get(name); got != "" {
			t.Fatalf("fetchBackendJSON forwarded %s=%q", name, got)
		}
	}
}
