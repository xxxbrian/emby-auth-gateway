package gateway

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"strings"
)

var errUnsupportedContentEncoding = errors.New("unsupported upstream content encoding")

// proxyResponseKind classifies an upstream response once so Range refetching,
// HEAD adjustment, media write-deadline clearing, header policy, and body
// writing all follow the same decision.
type proxyResponseKind uint8

const (
	proxyResponsePassthrough proxyResponseKind = iota
	proxyResponseMedia
	proxyResponseImage
	proxyResponseJSON
	proxyResponseM3U8
	proxyResponseScrubbedText
	proxyResponseSniff
	proxyResponseRewrittenBytes
)

// rewritesBody reports whether the gateway rewrites the representation's bytes,
// invalidating upstream byte ranges and entity validators.
func (k proxyResponseKind) rewritesBody() bool {
	return k == proxyResponseJSON || k == proxyResponseM3U8 || k == proxyResponseScrubbedText || k == proxyResponseRewrittenBytes
}

func (k proxyResponseKind) isMedia() bool { return k == proxyResponseMedia }

// classifyProxyResponse assigns a single proxyResponseKind for resp.
// It ignores method and body-less status codes so HEAD, 206, 416, and 200 share
// the same representation classification; callers check responseAllowsBody.
func classifyProxyResponse(r *http.Request, rel string, resp *http.Response) proxyResponseKind {
	if proxyScrubsText(resp) {
		return proxyResponseScrubbedText
	}
	ct := resp.Header.Get("Content-Type")
	trimmedCT := strings.TrimSpace(ct)
	if resp.StatusCode == http.StatusNotModified && !isJSONContentType(ct) && !isM3U8ContentType(ct) && !isImageContentType(ct) && !isM3U8PathResponse(rel, resp) {
		if isMediaResourcePath(rel) {
			return proxyResponseMedia
		}
		if isResourceRedirectPath(rel) {
			return proxyResponseImage
		}
		return proxyResponsePassthrough
	}
	switch {
	case isM3U8ContentType(ct):
		if isM3U8PlaylistStatus(resp.StatusCode) {
			return proxyResponseM3U8
		}
		return proxyResponseRewrittenBytes
	case isJSONContentType(ct):
		return proxyResponseJSON
	case isImageContentType(ct):
		return proxyResponseImage
	case isM3U8PathResponse(rel, resp):
		if isM3U8PlaylistStatus(resp.StatusCode) && isM3U8FallbackContentType(trimmedCT) {
			return proxyResponseM3U8
		}
		if trimmedCT == "" || isTextContentType(trimmedCT) {
			return proxyResponseRewrittenBytes
		}
		return proxyResponsePassthrough
	case isStreamingContentType(ct):
		return proxyResponseMedia
	case isMediaResourcePath(rel) && isRangedOrPartialMedia(r, resp):
		return proxyResponseMedia
	case trimmedCT == "":
		if resp.StatusCode == http.StatusOK {
			return proxyResponseSniff
		}
		if isMediaResourcePath(rel) {
			return proxyResponseMedia
		}
		return proxyResponseRewrittenBytes
	default:
		return proxyResponsePassthrough
	}
}

func isM3U8PathResponse(rel string, resp *http.Response) bool {
	if strings.HasSuffix(strings.ToLower(rel), ".m3u8") {
		return true
	}
	return resp != nil && resp.Request != nil && resp.Request.URL != nil && strings.HasSuffix(strings.ToLower(resp.Request.URL.Path), ".m3u8")
}

func isM3U8PlaylistStatus(status int) bool {
	return (status >= http.StatusOK && status < http.StatusMultipleChoices) || status == http.StatusRequestedRangeNotSatisfiable
}

func isM3U8FallbackContentType(trimmedCT string) bool {
	return trimmedCT == "" || isStreamingContentType(trimmedCT) || strings.HasPrefix(strings.ToLower(trimmedCT), "text/plain")
}

func isTextContentType(ct string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(ct)), "text/")
}

func isMediaResourcePath(rel string) bool {
	if len(rel) < 2 || rel[0] != '/' {
		return false
	}
	parts := strings.Split(rel[1:], "/")
	if len(parts) >= 3 && (strings.EqualFold(parts[0], "Videos") || strings.EqualFold(parts[0], "Audio")) && parts[1] != "" {
		return true
	}
	return len(parts) == 3 && strings.EqualFold(parts[0], "Items") && parts[1] != "" && strings.EqualFold(parts[2], "Download")
}

func isRangedOrPartialMedia(r *http.Request, resp *http.Response) bool {
	return resp.StatusCode == http.StatusPartialContent ||
		resp.StatusCode == http.StatusRequestedRangeNotSatisfiable ||
		strings.TrimSpace(resp.Header.Get("Content-Range")) != "" ||
		(r != nil && strings.TrimSpace(r.Header.Get("Range")) != "")
}

func shouldRefetchRewrittenRange(r *http.Request, rel string, kind proxyResponseKind, resp *http.Response) bool {
	if r == nil || r.Method != http.MethodGet {
		return false
	}
	if resp.StatusCode == http.StatusPartialContent && kind.rewritesBody() {
		return !promoteCompleteRange(resp)
	}
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && strings.TrimSpace(r.Header.Get("Range")) != "" {
		// On non-media routes (JSON APIs, playlists) a client Range can elicit
		// a 416 even with text/plain or empty Content-Type; retry whole.
		return kind.rewritesBody() || !routeMayServeUnrewrittenValidators(r, rel)
	}
	return false
}

var conditionalRequestHeaders = [...]string{"If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since"}

// withoutConditionalHeaders removes HTTP validator preconditions, cloning only when needed.
func withoutConditionalHeaders(h http.Header) http.Header {
	if h == nil {
		return nil
	}
	for _, name := range conditionalRequestHeaders {
		if len(h.Values(name)) > 0 {
			cloned := h.Clone()
			for _, key := range conditionalRequestHeaders {
				cloned.Del(key)
			}
			return cloned
		}
	}
	return h
}

// routeMayServeUnrewrittenValidators reports whether rel serves unrewritten
// resources whose upstream ETag/Last-Modified remain valid for conditionals.
func routeMayServeUnrewrittenValidators(r *http.Request, rel string) bool {
	if isM3U8PathResponse(rel, nil) {
		return false
	}
	return resourceRoute(r, rel) != resourceRouteNone || isMediaResourcePath(rel) || isResourceRedirectPath(rel)
}

func connectionNominatedHeaders(h http.Header) map[string]struct{} {
	var nominated map[string]struct{}
	for _, raw := range h.Values("Connection") {
		for _, part := range strings.Split(raw, ",") {
			if token := strings.TrimSpace(part); token != "" {
				if nominated == nil {
					nominated = make(map[string]struct{})
				}
				nominated[http.CanonicalHeaderKey(token)] = struct{}{}
			}
		}
	}
	return nominated
}

// commitProxyResponseHeaders writes allowed upstream headers and gateway
// cache/Vary policy for kind onto dst right before committing the status.
func commitProxyResponseHeaders(dst http.Header, r *http.Request, resp *http.Response, kind proxyResponseKind, rel string, session *Session, upstream upstreamRequestSnapshot, gatewayToken, publicGatewayBase, gatewayServerID string) {
	cookieRoute := resourceRouteFromContext(r)
	if cookieRoute != resourceRouteNone {
		dst.Del("Cache-Control")
		dst.Del("Vary")
	}
	nominated := connectionNominatedHeaders(resp.Header)
	for k, vals := range resp.Header {
		canonical := http.CanonicalHeaderKey(k)
		if isHopHeader(canonical) || canonical == "Content-Length" {
			continue
		}
		if _, hop := nominated[canonical]; hop || !allowedUpstreamResponseHeader(canonical, kind) {
			continue
		}
		for _, val := range vals {
			if canonical == "Location" || canonical == "Content-Location" {
				if val = rewriteResponseLocation(val, rel, session, upstream, gatewayToken, publicGatewayBase, gatewayServerID); val == "" {
					continue
				}
			} else if session != nil {
				val = rewriteStringWithSnapshot(val, session, upstream, gatewayToken, publicGatewayBase, gatewayServerID)
			}
			dst.Add(canonical, val)
		}
	}
	if kind.rewritesBody() {
		dropEntityRangeHeaders(dst)
		for _, name := range []string{"ETag", "Last-Modified", "Content-MD5", "Digest", "Content-Encoding", "Content-Length"} {
			dst.Del(name)
		}
	}
	applyProxyCachePolicy(dst, r, resp, kind, cookieRoute)
}

// allowedUpstreamResponseHeader enforces a per-class allow-list of upstream
// response headers, blocking origin-scoped headers (HSTS, Alt-Svc, NEL, CSP,
// CORS, Server, Set-Cookie, CF-*, etc.) and invalid validators on rewrites.
func allowedUpstreamResponseHeader(canonical string, kind proxyResponseKind) bool {
	switch canonical {
	case "Content-Type", "Content-Language", "Content-Disposition", "Location", "Content-Location", "Retry-After", "Date", "Vary":
		return true
	case "Cache-Control":
		return !kind.rewritesBody() && kind != proxyResponseImage
	case "Etag", "Last-Modified", "Content-Md5", "Digest", "Accept-Ranges", "Content-Range", "Content-Encoding":
		return !kind.rewritesBody()
	default:
		return false
	}
}

func applyProxyCachePolicy(dst http.Header, r *http.Request, resp *http.Response, kind proxyResponseKind, cookieRoute resourceRouteKind) {
	if !kind.rewritesBody() && cookieRoute != resourceRouteNone {
		applyResourceCachePolicy(dst, cookieRoute, resp.StatusCode)
		return
	}
	// Authenticated responses must never inherit shared upstream caching
	// directives; only media resource routes keep private cacheability.
	dst.Set("Cache-Control", "private, no-store")
	mergeProxyCredentialVary(dst, r, cookieRoute)
}

func mergeProxyCredentialVary(dst http.Header, r *http.Request, cookieRoute resourceRouteKind) {
	tokens := make([]string, 0, 5)
	if cookieRoute != resourceRouteNone {
		tokens = append(tokens, "Cookie")
	}
	if r != nil {
		for _, name := range []string{"Authorization", "X-Emby-Authorization", "X-Emby-Token", "X-MediaBrowser-Token"} {
			if len(r.Header.Values(name)) > 0 {
				tokens = append(tokens, name)
			}
		}
	}
	if len(tokens) == 0 {
		tokens = append(tokens, "Authorization", "X-Emby-Authorization", "X-Emby-Token")
	}
	mergeVaryTokens(dst, tokens...)
}

func mergeVaryTokens(h http.Header, tokens ...string) {
	values := h.Values("Vary")
	for _, value := range values {
		if strings.TrimSpace(value) == "*" {
			return
		}
	}
	seen := make(map[string]bool, len(values)+len(tokens))
	parts := make([]string, 0, len(values)+len(tokens))
	appendToken := func(token string) {
		token = strings.TrimSpace(token)
		if key := strings.ToLower(token); token != "" && !seen[key] {
			seen[key] = true
			parts = append(parts, token)
		}
	}
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			appendToken(part)
		}
	}
	for _, token := range tokens {
		appendToken(token)
	}
	h.Del("Vary")
	if len(parts) > 0 {
		h.Set("Vary", strings.Join(parts, ", "))
	}
}

func clearUpstreamResponseHeaders(w http.ResponseWriter) {
	versionVal := w.Header().Get(gatewayVersionHeader)
	for name := range w.Header() {
		delete(w.Header(), name)
	}
	if versionVal != "" {
		w.Header().Set(gatewayVersionHeader, versionVal)
	}
}

func decodeRewritableBody(resp *http.Response, limit int64) ([]byte, error) {
	reader, closeReader, err := openSniffableBody(resp)
	if err != nil {
		return nil, err
	}
	defer closeReader()
	return readLimited(reader, limit)
}

func openSniffableBody(resp *http.Response) (io.Reader, func(), error) {
	switch normalizeContentEncoding(resp.Header.Values("Content-Encoding")) {
	case "", "identity":
		return resp.Body, func() {}, nil
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, nil, err
		}
		return gz, func() { _ = gz.Close() }, nil
	default:
		return nil, nil, errUnsupportedContentEncoding
	}
}

func normalizeContentEncoding(values []string) string {
	var codings []string
	for _, raw := range values {
		for _, part := range strings.Split(raw, ",") {
			if token := strings.ToLower(strings.TrimSpace(part)); token != "" && token != "identity" {
				codings = append(codings, token)
			}
		}
	}
	return strings.Join(codings, ",")
}
