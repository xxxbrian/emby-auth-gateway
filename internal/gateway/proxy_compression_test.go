package gateway

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestAcceptsGzipCoding(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		header string
		want   bool
	}{
		{"", false}, {"br", false}, {"gzip", true}, {"GZip", true}, {"x-gzip", true}, {"gzipx", false}, {"xgzip", false},
		{"br, gzip", true}, {" gzip ", true}, {"gzip;q=1", true}, {"gzip;q=0.5", true}, {"gzip;q=0.001", true},
		{"gzip;q=0", false}, {"gzip;q=0.0", false}, {"gzip;q=.5", false}, {"gzip;q=2", false}, {"gzip;q=1.0000", false},
		{"gzip;q=x", false}, {"gzip;q", false}, {"gzip;qq=0", true}, {"gzip;x=1;q=0", true}, {"gzip;Q=0", false},
		{"*", true}, {"*;q=0.5", true}, {"*;q=0", false}, {"br, *;q=0", false},
		{"gzip;q=0, *;q=1", false}, {"gzip;q=0.5, *;q=0", true}, {"gzip;q=0, gzip;q=1", true},
		{"gzip;q=0\n*;q=1", false}, {"gzip;q=0.1, identity;q=0.9", true}, {"gzip, identity;q=0", true},
		{"identity;q=0", false}, {"x-gzip;q=0", false}, {"x-gzip;q=1", true}, {"gzip;q=0, x-gzip;q=1", false},
		{"x-gzip;q=1, gzip;q=0", false}, {"x-gzip;q=0, gzip;q=1", true}, {"x-gzip;q=0, gzip;q=0, *;q=1", false}, {"x-gzip;q=0, *;q=1", false},
	} {
		req := httptest.NewRequest(http.MethodGet, "http://gateway.test/emby/Items/item", nil)
		for _, value := range strings.Split(test.header, "\n") {
			req.Header.Add("Accept-Encoding", value)
		}
		if got := acceptsGzipCoding(req.Header); got != test.want {
			t.Errorf("acceptsGzipCoding(%q) = %v, want %v", test.header, got, test.want)
		}
	}
}
func compressionJSONBody(targetLen int) string {
	return `{"Pad":"` + strings.Repeat("a", targetLen-len(`{"Pad":""}`)-1) + `"}`
}
func gunzipBody(t *testing.T, data []byte) string {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	plain, readErr := io.ReadAll(reader)
	if readErr != nil {
		t.Fatalf("gunzip: %v", readErr)
	}
	return string(plain)
}
func compressionServer(t *testing.T, status int, contentType, body string, mutate func(*http.Response)) *Server {
	t.Helper()
	return newLifecycleTestServer(t, lifecycleRoundTripper(func(req *http.Request) (*http.Response, error) {
		if got := req.Header.Get("Accept-Encoding"); got != "" {
			t.Errorf("client Accept-Encoding was forwarded: %q", got)
		}
		resp := lifecycleResponse(status, contentType, io.NopCloser(strings.NewReader(body)))
		if mutate != nil {
			mutate(resp)
		}
		return resp, nil
	}))
}

// serveCompression round-trips one request through a loopback server so the wire
// carries net/http's own framing; the client never adds its own gzip offer.
func serveCompression(t *testing.T, server *Server, method, rel, accept, rangeHeader string) (*http.Response, []byte) {
	t.Helper()
	loopback := httptest.NewServer(server)
	t.Cleanup(loopback.Close)
	req, err := http.NewRequest(method, loopback.URL+"/emby"+rel, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	// Rewritten URLs embed the public base derived from the request host.
	req.Host = "gateway.test"
	for name, value := range map[string]string{"X-Emby-Token": "gateway-token", "Accept-Encoding": accept, "Range": rangeHeader} {
		if value != "" {
			req.Header.Set(name, value)
		}
	}
	resp, err := (&http.Client{Transport: &http.Transport{DisableCompression: true}}).Do(req)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp, body
}
func TestProxyCompressionRewritesAndBypasses(t *testing.T) {
	t.Parallel()
	json := compressionJSONBody(4096)
	jsonPayload := json + "\n"
	small, edge := compressionJSONBody(1023), compressionJSONBody(1024)
	playlist := "#EXTM3U\n#EXT-X-COMMENT:" + strings.Repeat("p", 1200) + "\n#EXTINF:8.0,\nseg-1.ts\n"
	playlistPayload := strings.Replace(playlist, "seg-1.ts", "http://gateway.test/emby/Videos/item/seg-1.ts?api_key=gateway-token", 1)
	text := strings.Repeat("plain text line\n", 100)
	// Eligible bodies compress to the negotiated representation with exact wire
	// length; untyped responses keep the inferred Content-Type on both variants.
	for _, test := range []struct {
		name, rel, contentType, accept, body, wantBody, encoding, vary, wantCT string
	}{
		{"json", "/Items/item", "application/json", "gzip", json, jsonPayload, "gzip", "Accept", "application/json"},
		{"json below threshold", "/Items/item", "application/json", "gzip", small, small + "\n", "", "", "application/json"},
		{"json at threshold", "/Items/item", "application/json", "gzip", edge, edge + "\n", "gzip", "", "application/json"},
		{"playlist untyped wildcard", "/Videos/item/master.m3u8", "", "br, *;q=0.5", playlist, playlistPayload, "gzip", "", "text/plain; charset=utf-8"},
		{"playlist untyped rejected", "/Videos/item/master.m3u8", "", "br, *;q=0", playlist, playlistPayload, "", "", "text/plain; charset=utf-8"},
		{"text", "/Items/item", "text/plain; charset=utf-8", "gzip", text, text, "gzip", "", "text/plain; charset=utf-8"},
		{"text no encoding offered", "/Items/item", "text/plain; charset=utf-8", "", text, text, "", "", "text/plain; charset=utf-8"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := compressionServer(t, http.StatusOK, test.contentType, test.body, func(resp *http.Response) {
				if test.vary != "" {
					resp.Header.Set("Vary", test.vary)
				}
			})
			resp, wire := serveCompression(t, server, http.MethodGet, test.rel, test.accept, "")
			header := resp.Header
			if resp.StatusCode != http.StatusOK || header.Get("Content-Encoding") != test.encoding || header.Get("Content-Type") != test.wantCT {
				t.Fatalf("status/encoding/type = %d/%q/%q, want 200/%q/%q", resp.StatusCode, header.Get("Content-Encoding"), header.Get("Content-Type"), test.encoding, test.wantCT)
			}
			got := string(wire)
			if test.encoding == "gzip" {
				got = gunzipBody(t, wire)
			}
			if got != test.wantBody {
				t.Errorf("representation mismatch: got %d bytes, want %d", len(got), len(test.wantBody))
			}
			if test.encoding == "gzip" && len(wire) >= len(test.wantBody) {
				t.Errorf("gzip body of %d bytes did not shrink the %d byte payload", len(wire), len(test.wantBody))
			}
			if got := header.Get("Content-Length"); got != strconv.Itoa(len(wire)) {
				t.Errorf("Content-Length = %q does not describe the %d wire bytes", got, len(wire))
			}
			if !headerHasToken(header, "Vary", "X-Emby-Token") || (test.vary != "" && !headerHasToken(header, "Vary", test.vary)) {
				t.Errorf("Vary = %q", header.Get("Vary"))
			}
			// Accept-Encoding belongs in Vary only when the negotiation outcome can change the representation.
			wantNegotiable := len(test.wantBody) >= 1024
			if got := headerHasToken(header, "Vary", "Accept-Encoding"); got != wantNegotiable {
				t.Errorf("Vary Accept-Encoding = %v, want %v: %q", got, wantNegotiable, header.Get("Vary"))
			}
		})
	}
	// Range slices and streaming bodies keep their upstream framing while a slice
	// spanning the whole entity is promoted to the compressed representation; HEAD
	// keeps its no-body rules.
	media := strings.Repeat("media-bytes-", 200)
	image := "\xff\xd8\xff\xfe" + strings.Repeat("x", 1200) + "\xff\xd9"
	short := strings.Repeat("range unavailable\n", 100)
	for _, test := range []struct {
		name, method, rel, contentType, body, rangeHeader, upstreamRange, encoding string
		status                                                                     int
		wholeRange                                                                 bool
	}{
		{"media stream", "GET", "/Videos/item/stream", "video/mp4", media, "", "", "", http.StatusOK, false},
		{"media partial", "GET", "/Videos/item/stream", "video/mp4", media[:64], "bytes=0-63", "bytes 0-63/2400", "", http.StatusPartialContent, false},
		{"image partial", "GET", "/Items/item/Images/Primary", "image/jpeg", image[:64], "bytes=0-63", "bytes 0-63/1214", "", http.StatusPartialContent, false},
		{"unsatisfied range", "GET", "/Videos/item/stream", "text/plain", short, "bytes=20-", "bytes */10", "", http.StatusRequestedRangeNotSatisfiable, false},
		{"promoted whole range", "GET", "/Items/item", "application/json", json, "bytes=0-1048575", "", "gzip", http.StatusPartialContent, true},
		{"head rewritten", "HEAD", "/Items/item", "application/json", json, "", "", "", http.StatusOK, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := compressionServer(t, test.status, test.contentType, test.body, func(resp *http.Response) {
				if test.upstreamRange != "" {
					resp.Header.Set("Content-Range", test.upstreamRange)
				}
				if test.wholeRange {
					resp.ContentLength = int64(len(test.body))
					resp.Header.Set("Content-Range", "bytes 0-"+strconv.Itoa(len(test.body)-1)+"/"+strconv.Itoa(len(test.body)))
				}
			})
			resp, wire := serveCompression(t, server, test.method, test.rel, "gzip", test.rangeHeader)
			header := resp.Header
			wantBody, wantRange, wantStatus := test.body, test.upstreamRange, test.status
			if test.wholeRange {
				wantBody, wantRange, wantStatus = test.body+"\n", "", http.StatusOK
			}
			if test.method == http.MethodHead {
				wantBody = ""
			}
			got := string(wire)
			if test.encoding == "gzip" {
				got = gunzipBody(t, wire)
			}
			if resp.StatusCode != wantStatus || got != wantBody {
				t.Fatalf("status/body = %d/%d bytes, want %d/%d", resp.StatusCode, len(got), wantStatus, len(wantBody))
			}
			if encoding, contentRange := header.Get("Content-Encoding"), header.Get("Content-Range"); encoding != test.encoding || contentRange != wantRange {
				t.Errorf("encoding/range = %q/%q, want %q/%q", encoding, contentRange, test.encoding, wantRange)
			}
			if test.method == http.MethodHead && header.Get("Content-Length") != "" {
				t.Errorf("HEAD Content-Length = %q, want empty for a rewritten body", header.Get("Content-Length"))
			}
			if test.method == http.MethodHead && (!headerHasToken(header, "Vary", "Accept-Encoding") || !headerHasToken(header, "Vary", "X-Emby-Token")) {
				t.Errorf("HEAD Vary = %q", header.Get("Vary"))
			}
		})
	}
}
