package gateway

import (
	"bytes"
	"errors"
	"html"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	errUnsafeProxyText = errors.New("backend text response could not be safely scrubbed")
	escapedTextByte    = regexp.MustCompile(`%[0-9a-fA-F]{2}`)
)

func proxyScrubsText(resp *http.Response) bool {
	contentType := resp.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		leading, _, _ := strings.Cut(contentType, ";")
		leading = strings.TrimSpace(leading)
		if isProxyTextMediaType(strings.ToLower(leading)) {
			return true
		}
		nonToken := func(char rune) bool {
			return !strings.ContainsRune("!#$%&'*+-.^_`|~0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz", char)
		}
		const bareText = "text"
		if len(leading) > len(bareText) && strings.EqualFold(leading[:len(bareText)], bareText) && nonToken(rune(leading[len(bareText)])) {
			return true
		}
		kind, subtype, hasSlash := strings.Cut(leading, "/")
		if !hasSlash || kind == "" || strings.IndexFunc(kind, nonToken) >= 0 {
			return false
		}
		if end := strings.IndexFunc(subtype, nonToken); end >= 0 {
			subtype = subtype[:end]
		}
		return subtype != "" && isProxyTextMediaType(strings.ToLower(kind+"/"+subtype))
	}
	if mediaType == "text/plain" && resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices && responseIsM3U8(resp) {
		return false
	}
	return isProxyTextMediaType(mediaType)
}

func isProxyTextMediaType(mediaType string) bool {
	return mediaType == "text" || strings.HasPrefix(mediaType, "text/") || strings.HasSuffix(mediaType, "/xml") || strings.HasSuffix(mediaType, "+xml")
}

func (s *Server) readScrubbedProxyText(resp *http.Response, session *Session, upstream upstreamRequestSnapshot) ([]byte, error) {
	mediaType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	charset := strings.ToLower(params["charset"])
	encoding := strings.TrimSpace(strings.Join(resp.Header.Values("Content-Encoding"), ","))
	if err != nil || !strings.Contains(mediaType, "/") || charset != "" && charset != "utf-8" && charset != "us-ascii" ||
		encoding != "" && !strings.EqualFold(encoding, "identity") ||
		resp.StatusCode == http.StatusPartialContent && !promoteCompleteRange(resp) || resp.ContentLength > proxyJSONLimit {
		return nil, errUnsafeProxyText
	}
	data, err := readLimited(resp.Body, proxyJSONLimit)
	if err != nil {
		return nil, err
	}
	if s.meter != nil {
		s.meter.AddIngress(int64(len(data)))
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 || resp.ContentLength > 0 && int64(len(data)) != resp.ContentLength {
		return nil, errUnsafeProxyText
	}
	out := rewriteBytesWithSnapshot(data, session, upstream, "[redacted]", "", s.cfg.GatewayServerID)
	if upstream.token != "" && textContainsCredential(string(out), upstream.token) {
		return nil, errUnsafeProxyText
	}
	return out, nil
}

func textContainsCredential(text, token string) bool {
	entities := html.UnescapeString(text)
	if strings.Contains(text, token) || strings.Contains(entities, token) {
		return true
	}
	decoded := escapedTextByte.ReplaceAllStringFunc(entities, func(escape string) string {
		value, _ := url.PathUnescape(escape)
		return value
	})
	return strings.Contains(decoded, token) || strings.Contains(html.UnescapeString(decoded), token)
}

func scrubbedTextHeaders(header http.Header) {
	dropEntityRangeHeaders(header)
	for _, name := range []string{"Content-Length", "Content-Encoding", "ETag", "Last-Modified", "Content-MD5", "Digest", "Content-Digest", "Repr-Digest"} {
		header.Del(name)
	}
	header.Set("Cache-Control", "no-store")
}
