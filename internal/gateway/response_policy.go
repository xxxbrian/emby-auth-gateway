package gateway

import (
	"compress/gzip"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
)

var errUnsupportedContentEncoding = errors.New("unsupported upstream content encoding")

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

func (kind proxyResponseKind) rewritesBody() bool {
	return kind == proxyResponseJSON || kind == proxyResponseM3U8 || kind == proxyResponseScrubbedText || kind == proxyResponseRewrittenBytes
}

func classifyProxyResponse(r *http.Request, rel string, resp *http.Response) proxyResponseKind {
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))
	mediaType, _, mediaTypeErr := mime.ParseMediaType(contentType)
	status := resp.StatusCode
	success := status >= http.StatusOK && status < http.StatusMultipleChoices
	upstreamPlaylist := responseIsM3U8(resp)
	playlistRoute := isM3U8Path(rel) || upstreamPlaylist
	plainTextPlaylist := mediaTypeErr == nil && mediaType == "text/plain" && success && upstreamPlaylist
	if !plainTextPlaylist && isProxyTextContentType(contentType, mediaType, mediaTypeErr) {
		return proxyResponseScrubbedText
	}
	streaming := strings.HasPrefix(mediaType, "audio/") || strings.HasPrefix(mediaType, "video/") || mediaType == "application/octet-stream"
	switch {
	case isJSONMediaType(mediaType):
		return proxyResponseJSON
	case playlistRoute && !success:
		return proxyResponseRewrittenBytes
	case status == http.StatusPartialContent && mediaType == "multipart/byteranges" &&
		(playlistRoute || !routeMayServeUnrewrittenValidators(rel)):
		return proxyResponseRewrittenBytes
	case strings.HasPrefix(mediaType, "image/"):
		return proxyResponseImage
	}
	switch mediaType {
	case "application/vnd.apple.mpegurl", "application/x-mpegurl", "audio/mpegurl":
		if success {
			return proxyResponseM3U8
		}
		return proxyResponseRewrittenBytes
	}
	if playlistRoute {
		if contentType == "" || plainTextPlaylist || streaming {
			return proxyResponseM3U8
		}
		return proxyResponsePassthrough
	}
	if streaming {
		return proxyResponseMedia
	}
	switch resourcePathKind(rel) {
	case resourceRouteMedia:
		if status == http.StatusNotModified || status == http.StatusPartialContent ||
			(contentType == "" && !responseAllowsBody(r.Method, status)) ||
			(success && contentType != "" && (resp.Header.Get("Content-Range") != "" || r.Header.Get("Range") != "")) {
			return proxyResponseMedia
		}
	case resourceRouteImage:
		if status == http.StatusNotModified || (contentType == "" && (status == http.StatusPartialContent || r.Method == http.MethodHead)) {
			return proxyResponseImage
		}
		if status == http.StatusRequestedRangeNotSatisfiable {
			return proxyResponsePassthrough
		}
	}
	if contentType == "" {
		if status == http.StatusOK && r.Method != http.MethodHead {
			return proxyResponseSniff
		}
		return proxyResponseRewrittenBytes
	}
	return proxyResponsePassthrough
}

func responseIsM3U8(resp *http.Response) bool {
	return resp.Request != nil && resp.Request.URL != nil && isM3U8Path(resp.Request.URL.Path)
}

func isM3U8Path(rel string) bool {
	return len(rel) >= len(".m3u8") && strings.EqualFold(rel[len(rel)-len(".m3u8"):], ".m3u8")
}

var conditionalRequestHeaders = [...]string{"If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since", "If-Range"}

func withoutConditionalHeaders(h http.Header) http.Header {
	for _, name := range conditionalRequestHeaders {
		if len(h.Values(name)) > 0 {
			h = h.Clone()
			for _, key := range conditionalRequestHeaders {
				h.Del(key)
			}
			break
		}
	}
	return h
}

func routeMayServeUnrewrittenValidators(rel string) bool {
	return !isM3U8Path(rel) && isResourceRedirectPath(rel)
}

func connectionNominatedHeaders(h http.Header) map[string]struct{} {
	values := h.Values("Connection")
	if len(values) == 0 {
		return nil
	}
	nominated := make(map[string]struct{})
	for _, value := range values {
		for part := range strings.SplitSeq(value, ",") {
			nominated[http.CanonicalHeaderKey(strings.TrimSpace(part))] = struct{}{}
		}
	}
	return nominated
}

func commitProxyResponseHeaders(dst http.Header, r *http.Request, resp *http.Response, kind proxyResponseKind, rel string, session *Session, upstream upstreamRequestSnapshot, gatewayToken, publicGatewayBase, gatewayServerID string) {
	cookieRoute := resourceRouteFromContext(r)
	dst.Del("Cache-Control")
	nominated := connectionNominatedHeaders(resp.Header)
	rewritten := kind.rewritesBody() || resp.Uncompressed
	for key, values := range resp.Header {
		key = http.CanonicalHeaderKey(key)
		if _, hop := nominated[key]; hop || !allowedUpstreamResponseHeader(key, rewritten) {
			continue
		}
		for _, value := range values {
			if key == "Location" || key == "Content-Location" {
				value = rewriteResponseLocation(value, rel, session, upstream, gatewayToken, publicGatewayBase, gatewayServerID)
				if value == "" {
					continue
				}
			} else if session != nil {
				value = rewriteStringWithSnapshot(value, session, upstream, gatewayToken, publicGatewayBase, gatewayServerID)
			}
			dst.Add(key, value)
		}
	}
	if kind == proxyResponseScrubbedText && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable &&
		!shouldIgnoreUnsatisfiedRange(rel, kind, resp) {
		values := resp.Header.Values("Content-Range")
		if _, hop := nominated["Content-Range"]; !hop && len(values) == 1 && validUnsatisfiedContentRange(values[0]) {
			dst.Set("Content-Range", values[0])
		}
	}
	if !rewritten && cookieRoute != resourceRouteNone {
		applyResourceCachePolicy(dst, cookieRoute, resp.StatusCode)
	} else {
		applyPersonalizedCachePolicy(dst, cookieRoute)
	}
}

func allowedUpstreamResponseHeader(name string, rewritten bool) bool {
	switch name {
	case "Content-Type", "Content-Language", "Content-Disposition", "Location", "Content-Location", "Retry-After", "Date", "Vary":
		return true
	case "Cache-Control", "Etag", "Last-Modified", "Content-Md5", "Digest", "Accept-Ranges", "Content-Range", "Content-Encoding":
		return !rewritten
	default:
		return false
	}
}

func applyPersonalizedCachePolicy(dst http.Header, cookieRoute resourceRouteKind) {
	dst.Set("Cache-Control", "private, no-store")
	tokens := []string{"Authorization", "X-Emby-Authorization", "X-Emby-Token", "X-MediaBrowser-Token", "Cookie"}
	if cookieRoute == resourceRouteNone {
		tokens = tokens[:len(tokens)-1]
	}
	mergeVaryTokens(dst, tokens...)
}

func decodeRewritableBody(resp *http.Response, limit int64) ([]byte, error) {
	reader, decoder, err := proxyBodyReader(resp)
	if err != nil {
		return nil, err
	}
	if decoder != nil {
		defer decoder.Close()
	}
	return readLimited(reader, limit)
}

func proxyBodyReader(resp *http.Response) (io.Reader, *gzip.Reader, error) {
	var compressed bool
	for _, value := range resp.Header.Values("Content-Encoding") {
		for part := range strings.SplitSeq(value, ",") {
			switch strings.ToLower(strings.TrimSpace(part)) {
			case "", "identity":
				continue
			case "gzip", "x-gzip":
				if !compressed {
					compressed = true
					continue
				}
			}
			return nil, nil, errUnsupportedContentEncoding
		}
	}
	if !compressed {
		return resp.Body, nil, nil
	}
	decoder, err := gzip.NewReader(resp.Body)
	return decoder, decoder, err
}
