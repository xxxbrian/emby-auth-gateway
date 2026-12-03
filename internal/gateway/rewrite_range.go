package gateway

import (
	"mime"
	"net/http"
	"strconv"
	"strings"
)

// Range requests and rewritten bodies.
//
// The gateway rewrites JSON and M3U8 bodies (server ids, URLs, tokens), so a
// byte range of the upstream body is not a byte range of what the client
// gets: rewriting a slice yields a broken fragment, and the upstream
// Content-Range describes the pre-rewrite entity. CDNs that fetch from origin
// in Range slices then announce the upstream total as Content-Length and the
// client truncates or rejects the longer rewritten body.
//
// Range is defined only for GET (RFC 9110 §14.2), so methods other than GET
// and HEAD (kept for native players probing media) never forward it. A GET
// that may be media keeps forwarding it, because only the upstream response
// says whether the body is rewritten; when it is, the gateway answers 200
// with the whole rewritten body, which a server may always do for a Range
// request.

// withoutRangeHeaders returns h without Range and If-Range, cloning only
// when there is something to drop.
func withoutRangeHeaders(h http.Header) http.Header {
	if h == nil || (h.Get("Range") == "" && h.Get("If-Range") == "") {
		return h
	}
	h = h.Clone()
	h.Del("Range")
	h.Del("If-Range")
	return h
}

func shouldRefetchRewrittenRange(r *http.Request, rel string, kind proxyResponseKind, resp *http.Response) bool {
	if r.Method != http.MethodGet || kind == proxyResponseMedia || kind == proxyResponseImage {
		return false
	}
	if resp.StatusCode == http.StatusPartialContent && kind.rewritesBody() {
		return !promoteCompleteRange(resp)
	}
	return resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && r.Header.Get("Range") != "" &&
		shouldIgnoreUnsatisfiedRange(rel, kind, resp)
}

func shouldIgnoreUnsatisfiedRange(rel string, kind proxyResponseKind, resp *http.Response) bool {
	return !routeMayServeUnrewrittenValidators(rel) ||
		(kind.rewritesBody() && (kind != proxyResponseScrubbedText || responseIsM3U8(resp)))
}

// promoteCompleteRange turns a 206 whose Content-Range spans the whole
// entity (bytes 0-(N-1)/N, the usual result of a CDN slice larger than an API
// response) into the equivalent 200. It reports false for a true partial.
func promoteCompleteRange(resp *http.Response) bool {
	size, ok := completeContentRange(resp.Header.Get("Content-Range"))
	if !ok || (resp.ContentLength >= 0 && resp.ContentLength != size) {
		return false
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType == "multipart/byteranges" {
		return false
	}
	resp.StatusCode = http.StatusOK
	resp.Status = "200 OK"
	resp.ContentLength = size
	resp.Header.Del("Content-Range")
	return true
}

func completeContentRange(value string) (int64, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(value), "bytes ")
	if !ok {
		return 0, false
	}
	span, total, ok := strings.Cut(rest, "/")
	if !ok {
		return 0, false
	}
	first, last, ok := strings.Cut(span, "-")
	if !ok {
		return 0, false
	}
	size, err := strconv.ParseInt(total, 10, 64)
	if err != nil || size <= 0 {
		return 0, false
	}
	start, err1 := strconv.ParseInt(first, 10, 64)
	end, err2 := strconv.ParseInt(last, 10, 64)
	if err1 != nil || err2 != nil || start != 0 || end != size-1 {
		return 0, false
	}
	return size, true
}

func validUnsatisfiedContentRange(value string) bool {
	unit, size, ok := strings.Cut(value, " */")
	return ok && len(unit) == len("bytes") && strings.EqualFold(unit, "bytes") && size != "" && strings.IndexFunc(size, func(digit rune) bool {
		return digit < '0' || digit > '9'
	}) < 0
}
