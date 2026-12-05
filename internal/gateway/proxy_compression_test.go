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
	// A newline inside a header fixture sends the parts as separate header values.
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
		{"identity;q=0", false}, {"x-gzip;q=0", false},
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

// compressionJSONBody returns JSON the rewritten writer emits as exactly
// targetLen bytes including its trailing newline.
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

// compressionServer serves one upstream fixture and asserts that the client's
// Accept-Encoding is never forwarded upstream.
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

func serveCompression(t *testing.T, server *Server, method, rel, accept, rangeHeader string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://gateway.test/emby"+rel, nil)
	req.Header.Set("X-Emby-Token", "gateway-token")
	if accept != "" {
		req.Header.Set("Accept-Encoding", accept)
	}
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	writer := httptest.NewRecorder()
	server.ServeHTTP(writer, req)
	return writer
}

func decodedRepresentation(t *testing.T, writer *httptest.ResponseRecorder) string {
	t.Helper()
	if writer.Header().Get("Content-Encoding") == "gzip" {
		return gunzipBody(t, writer.Body.Bytes())
	}
	return writer.Body.String()
}

func TestProxyCompressesRewrittenRepresentations(t *testing.T) {
	t.Parallel()
	json := compressionJSONBody(4096)
	small := compressionJSONBody(1023)
	edge := compressionJSONBody(1024)
	playlist := "#EXTM3U\n#EXT-X-COMMENT:" + strings.Repeat("p", 1200) + "\n#EXTINF:8.0,\nseg-1.ts\n"
	playlistPayload := strings.Replace(playlist, "seg-1.ts", "http://gateway.test/emby/Videos/item/seg-1.ts?api_key=gateway-token", 1)
	text := strings.Repeat("plain text line\n", 100)
	for _, test := range []struct {
		name, rel, contentType, accept, body, wantBody, encoding, vary string
	}{
		{"json", "/Items/item", "application/json", "gzip", json, json + "\n", "gzip", "Accept"},
		{"json below threshold", "/Items/item", "application/json", "gzip", small, small + "\n", "", ""},
		{"json at threshold", "/Items/item", "application/json", "gzip", edge, edge + "\n", "gzip", ""},
		{"playlist wildcard", "/Videos/item/master.m3u8", "application/vnd.apple.mpegurl", "br, *;q=0.5", playlist, playlistPayload, "gzip", ""},
		{"playlist rejected", "/Videos/item/master.m3u8", "application/vnd.apple.mpegurl", "br, *;q=0", playlist, playlistPayload, "", ""},
		{"text", "/Items/item", "text/plain; charset=utf-8", "gzip", text, text, "gzip", ""},
		{"text no encoding offered", "/Items/item", "text/plain; charset=utf-8", "", text, text, "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := compressionServer(t, http.StatusOK, test.contentType, test.body, func(resp *http.Response) {
				if test.vary != "" {
					resp.Header.Set("Vary", test.vary)
				}
			})
			writer := serveCompression(t, server, http.MethodGet, test.rel, test.accept, "")
			header := writer.Header()
			if writer.Code != http.StatusOK || header.Get("Content-Encoding") != test.encoding {
				t.Fatalf("status/encoding = %d/%q, want 200/%q", writer.Code, header.Get("Content-Encoding"), test.encoding)
			}
			if got := decodedRepresentation(t, writer); got != test.wantBody {
				t.Errorf("representation mismatch: got %d bytes, want %d", len(got), len(test.wantBody))
			}
			if got := header.Get("Content-Length"); got != strconv.Itoa(writer.Body.Len()) {
				t.Errorf("Content-Length = %q does not describe the %d wire bytes", got, writer.Body.Len())
			}
			if !headerHasToken(header, "Vary", "X-Emby-Token") || (test.vary != "" && !headerHasToken(header, "Vary", test.vary)) {
				t.Errorf("Vary = %q", header.Get("Vary"))
			}
			// Accept-Encoding belongs in Vary only when the representation is
			// large enough that the negotiation outcome can change it.
			wantNegotiable := len(test.wantBody) >= 1024
			if got := headerHasToken(header, "Vary", "Accept-Encoding"); got != wantNegotiable {
				t.Errorf("Vary Accept-Encoding = %v, want %v: %q", got, wantNegotiable, header.Get("Vary"))
			}
		})
	}
}

// Range slices and streaming bodies keep their upstream framing while a slice
// spanning the whole entity is promoted to the compressed representation;
// HEAD keeps its no-body rules.
func TestProxyCompressionBypassesRangesMediaAndHead(t *testing.T) {
	t.Parallel()
	json := compressionJSONBody(4096)
	media := strings.Repeat("media-bytes-", 200)
	image := "\xff\xd8\xff\xfe" + strings.Repeat("x", 1200) + "\xff\xd9"
	text := strings.Repeat("range unavailable\n", 100)
	for _, test := range []struct {
		name, method, rel, contentType, body, rangeHeader, upstreamRange, encoding string
		status                                                                     int
		wholeRange                                                                 bool
	}{
		{"media stream", "GET", "/Videos/item/stream", "video/mp4", media, "", "", "", http.StatusOK, false},
		{"media partial", "GET", "/Videos/item/stream", "video/mp4", media[:64], "bytes=0-63", "bytes 0-63/2400", "", http.StatusPartialContent, false},
		{"image partial", "GET", "/Items/item/Images/Primary", "image/jpeg", image[:64], "bytes=0-63", "bytes 0-63/1214", "", http.StatusPartialContent, false},
		{"unsatisfied range", "GET", "/Videos/item/stream", "text/plain", text, "bytes=20-", "bytes */10", "", http.StatusRequestedRangeNotSatisfiable, false},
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
			writer := serveCompression(t, server, test.method, test.rel, "gzip", test.rangeHeader)
			header := writer.Header()
			wantBody, wantRange, wantStatus := test.body, test.upstreamRange, test.status
			if test.wholeRange {
				wantBody, wantRange, wantStatus = test.body+"\n", "", http.StatusOK
			}
			if test.method == http.MethodHead {
				wantBody = ""
			}
			if writer.Code != wantStatus || decodedRepresentation(t, writer) != wantBody {
				t.Fatalf("status/body = %d/%d bytes, want %d/%d", writer.Code, writer.Body.Len(), wantStatus, len(wantBody))
			}
			if got := header.Get("Content-Encoding"); got != test.encoding {
				t.Errorf("Content-Encoding = %q, want %q", got, test.encoding)
			}
			if got := header.Get("Content-Range"); got != wantRange {
				t.Errorf("Content-Range = %q, want %q", got, wantRange)
			}
			if test.method == http.MethodHead {
				if got := header.Get("Content-Length"); got != "" {
					t.Errorf("HEAD Content-Length = %q, want empty for a rewritten body", got)
				}
				if !headerHasToken(header, "Vary", "Accept-Encoding") || !headerHasToken(header, "Vary", "X-Emby-Token") {
					t.Errorf("HEAD Vary = %q", header.Get("Vary"))
				}
			}
		})
	}
}
