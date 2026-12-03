package gateway

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	anonymousImageBodyLimit       = 32 << 20
	anonymousImageBufferLimit     = 128 << 10
	anonymousImageBufferBudget    = 4 << 20
	anonymousImageConcurrency     = anonymousImageBufferBudget / anonymousImageBufferLimit
	anonymousImageQueueTimeout    = 250 * time.Millisecond
	anonymousImageReadIdleTimeout = proxyResponseHeaderTimeout
)

func isAnonymousItemImageRoute(r *http.Request, rel string) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if !canonicalResourceRoute(r, rel) {
		return false
	}
	parts := strings.Split(rel[1:], "/")
	if len(parts) != 4 && len(parts) != 5 {
		return false
	}
	if !strings.EqualFold(parts[0], "Items") || parts[1] == "" || !strings.EqualFold(parts[2], "Images") || parts[3] == "" {
		return false
	}
	if len(parts) == 5 {
		if parts[4] == "" {
			return false
		}
		for _, r := range parts[4] {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

func hasReservedResourceCookie(r *http.Request) bool {
	for _, value := range r.Header.Values("Cookie") {
		for _, part := range strings.Split(value, ";") {
			name, _, _ := strings.Cut(strings.TrimSpace(part), "=")
			if name == resourceCookieName {
				return true
			}
		}
	}
	return false
}

func (s *Server) handleAnonymousItemImage(w http.ResponseWriter, r *http.Request, rel string) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	if !s.acquireAnonymousImageSlot(ctx) {
		abortIfAnonymousImageCanceled(w, ctx)
		writeAnonymousImageError(w, http.StatusServiceUnavailable)
		return
	}
	defer func() { <-s.anonymousImageSlots }()
	abortIfAnonymousImageCanceled(w, ctx)
	origin, ok := s.ValidatedAnonymousImageOrigin(ctx)
	abortIfAnonymousImageCanceled(w, ctx)
	if !ok {
		http.Error(w, "anonymous image service unavailable", http.StatusServiceUnavailable)
		return
	}
	query, err := anonymousImageQuery(r.URL.RawQuery)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	u, err := backendURL(origin.BaseURL, rel)
	if err != nil {
		http.Error(w, "anonymous image service unavailable", http.StatusServiceUnavailable)
		return
	}
	upstreamURL, err := url.Parse(u)
	if err != nil {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	upstreamURL.RawQuery = query
	upstreamCtx, cancelUpstream := context.WithCancel(ctx)
	defer cancelUpstream()
	req, err := http.NewRequestWithContext(upstreamCtx, r.Method, upstreamURL.String(), nil)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	copyAnonymousImageRequestHeaders(req.Header, r.Header)
	identity := origin.ClientIdentity.WithDefaults()
	req.Header.Set("User-Agent", identity.UserAgent)
	req.Header.Set("X-Emby-Authorization", backendAuthHeader(identity, "", "").String())
	resp, err := s.anonymousImageClient.Do(req)
	if err != nil {
		abortIfAnonymousImageCanceled(w, ctx)
		writeAnonymousImageError(w, http.StatusBadGateway)
		return
	}
	resp.Body = anonymousImageIdleBody{ReadCloser: resp.Body, cancel: cancelUpstream}
	defer resp.Body.Close()
	s.writeAnonymousImageResponse(w, r, rel, resp)
}

type anonymousImageIdleBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (body anonymousImageIdleBody) Read(buffer []byte) (count int, err error) {
	timer := time.AfterFunc(anonymousImageReadIdleTimeout, body.cancel)
	defer func() {
		if !timer.Stop() {
			count, err = 0, context.DeadlineExceeded
		}
	}()
	return body.ReadCloser.Read(buffer)
}

func abortIfAnonymousImageCanceled(w http.ResponseWriter, ctx context.Context) {
	if ctx.Err() != nil {
		clear(w.Header())
		panic(http.ErrAbortHandler)
	}
}

func newAnonymousImageClient(proxyClient *http.Client) *http.Client {
	transport := proxyClient.Transport
	if transport == nil {
		transport = defaultProxyTransport()
	}
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (s *Server) acquireAnonymousImageSlot(ctx context.Context) bool {
	select {
	case s.anonymousImageSlots <- struct{}{}:
		return true
	default:
	}
	select {
	case s.anonymousImageQueue <- struct{}{}:
		defer func() { <-s.anonymousImageQueue }()
	default:
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, anonymousImageQueueTimeout)
	defer cancel()
	select {
	case s.anonymousImageSlots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func anonymousImageQuery(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	parts := strings.Split(raw, "&")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		key, value, hasValue := strings.Cut(part, "=")
		decodedKey, err := url.QueryUnescape(key)
		if err != nil {
			return "", errMalformedQuery
		}
		if isStrictQueryAuthKey(decodedKey) || decodedKey == genericQueryAuthKey {
			continue
		}
		if strings.EqualFold(decodedKey, "UserId") || strings.EqualFold(decodedKey, "ServerId") {
			if hasValue {
				decodedValue, err := url.QueryUnescape(value)
				if err != nil {
					return "", errMalformedQuery
				}
				if strings.TrimSpace(decodedValue) != "" {
					return "", errors.New("identity selector")
				}
			}
			continue
		}
		if hasValue {
			if _, err := url.QueryUnescape(value); err != nil {
				return "", errMalformedQuery
			}
		}
		out = append(out, part)
	}
	return strings.Join(out, "&"), nil
}

func copyAnonymousImageRequestHeaders(dst, src http.Header) {
	for _, name := range []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since", "Accept"} {
		for _, value := range src.Values(name) {
			dst.Add(name, value)
		}
	}
}

func (s *Server) writeAnonymousImageResponse(w http.ResponseWriter, r *http.Request, rel string, resp *http.Response) {
	abortIfAnonymousImageCanceled(w, r.Context())
	w.Header().Set("Cache-Control", "no-store")
	if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest && resp.StatusCode != http.StatusNotModified {
		writeAnonymousImageError(w, http.StatusBadGateway)
		return
	}
	switch resp.StatusCode {
	case http.StatusNotModified:
		copyAnonymousImageResponseHeaders(w.Header(), resp.Header)
		w.WriteHeader(http.StatusNotModified)
		return
	case http.StatusOK:
		s.writeAnonymousFullImage(w, r, rel, resp)
		return
	case http.StatusPartialContent:
		s.writeAnonymousPartialImage(w, r, rel, resp)
		return
	default:
		w.WriteHeader(resp.StatusCode)
		return
	}
}

func (s *Server) writeAnonymousFullImage(w http.ResponseWriter, r *http.Request, rel string, resp *http.Response) {
	if !isImageContentType(resp.Header.Get("Content-Type")) {
		writeAnonymousImageError(w, http.StatusBadGateway)
		return
	}
	if r.Method == http.MethodHead {
		copyAnonymousImageResponseHeaders(w.Header(), resp.Header)
		w.WriteHeader(http.StatusOK)
		return
	}
	validator := newImageStreamValidator(io.Discard, resp.Header.Get("Content-Type"), resp.ContentLength)
	if validator.mediaType == "" || resp.ContentLength == 0 || resp.ContentLength > anonymousImageBodyLimit {
		writeAnonymousImageError(w, http.StatusBadGateway)
		return
	}
	buffered := resp.ContentLength > 0 && resp.ContentLength < anonymousImageBufferLimit
	probeSize, bufferSize := imageValidationTailSize, mediaCopyBufferSize
	if buffered {
		probeSize = int(resp.ContentLength) + 1
		bufferSize = probeSize
	}
	src := bufio.NewReaderSize(newCountedReader(io.LimitReader(resp.Body, anonymousImageBodyLimit+1), s.meter, nil), bufferSize)
	body, err := src.Peek(probeSize)
	abortIfAnonymousImageCanceled(w, r.Context())
	if (err != nil && err != io.EOF) || !imageSignatureMatches(validator.mediaType, body) {
		writeAnonymousImageReadError(w, err)
		return
	}
	if buffered {
		_, validationErr := validator.Write(body)
		if validationErr == nil {
			validationErr = validator.Finish()
		}
		abortIfAnonymousImageCanceled(w, r.Context())
		if validationErr != nil {
			writeAnonymousImageError(w, http.StatusBadGateway)
			return
		}
		copyAnonymousImageResponseHeaders(w.Header(), resp.Header)
		if !hasNoStoreDirective(resp.Header.Values("Cache-Control")) &&
			!headerHasToken(resp.Header, "Cache-Control", "no-cache") &&
			!headerHasToken(resp.Header, "Vary", "*") && resp.Header.Get("Content-Range") == "" {
			w.Header().Set("Cache-Control", "private, max-age=60, must-revalidate")
			w.Header().Set("Vary", "Accept, Authorization, Cookie, X-Emby-Authorization, X-Emby-Token, X-MediaBrowser-Token")
		}
		setContentLength(w.Header(), resp.ContentLength)
		w.WriteHeader(http.StatusOK)
		_, _ = countEgressWrite(w, s.meter, nil, body)
		return
	}
	copyAnonymousImageResponseHeaders(w.Header(), resp.Header)
	setContentLength(w.Header(), resp.ContentLength)
	w.WriteHeader(http.StatusOK)
	validator.dst = newCountedWriter(w, s.meter, nil)
	n, err := io.Copy(validator, src)
	if err == nil && n > anonymousImageBodyLimit {
		err = errInvalidImageBody
	}
	if err == nil {
		err = validator.Finish()
	}
	if err != nil {
		if r.Context().Err() == nil {
			s.abortProxyBody(r, rel, nil, err)
		}
		panic(http.ErrAbortHandler)
	}
}

func (s *Server) writeAnonymousPartialImage(w http.ResponseWriter, r *http.Request, rel string, resp *http.Response) {
	expectedLength, ok := anonymousContentRangeLength(resp.Header.Get("Content-Range"), resp.ContentLength)
	if !isImageContentType(resp.Header.Get("Content-Type")) || !ok {
		writeAnonymousImageError(w, http.StatusBadGateway)
		return
	}
	if r.Method == http.MethodHead {
		copyAnonymousImageResponseHeaders(w.Header(), resp.Header)
		w.WriteHeader(http.StatusPartialContent)
		return
	}
	var first [1]byte
	n, err := resp.Body.Read(first[:])
	abortIfAnonymousImageCanceled(w, r.Context())
	if (err != nil && err != io.EOF) || n != 1 {
		writeAnonymousImageReadError(w, err)
		return
	}
	copyAnonymousImageResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(http.StatusPartialContent)
	// The first byte is re-fed so it is counted as ingress/egress with the rest.
	s.copyAnonymousImageRangeOrAbort(w, r, rel, io.MultiReader(bytes.NewReader(first[:]), resp.Body), expectedLength)
}

// copyAnonymousImageRangeOrAbort streams an anonymous image range. Images
// are not media: the copy takes no media-gate hold (so it never blocks a
// non-force reconfigure) and opens no media transfer, but it keeps the
// expected-length check, aggregate bandwidth counting, the failure audit and
// the http.ErrAbortHandler semantics of media copies.
func (s *Server) copyAnonymousImageRangeOrAbort(w http.ResponseWriter, r *http.Request, rel string, src io.Reader, expectedLength int64) {
	result := copyMediaBody(newCountedWriter(w, s.meter, nil), newCountedReader(src, s.meter, nil), expectedLength)
	if result.Err == nil {
		return
	}
	if r.Context().Err() == nil {
		s.auditMediaCopyFailure(r, rel, http.StatusPartialContent, nil, result)
	}
	panic(http.ErrAbortHandler)
}

func anonymousContentRangeLength(value string, contentLength int64) (int64, bool) {
	parts := strings.Fields(value)
	if len(parts) != 2 || parts[0] != "bytes" {
		return 0, false
	}
	rangeAndTotal := strings.Split(parts[1], "/")
	if len(rangeAndTotal) != 2 {
		return 0, false
	}
	rangeParts := strings.Split(rangeAndTotal[0], "-")
	if len(rangeParts) != 2 {
		return 0, false
	}
	start, err := strconv.ParseInt(rangeParts[0], 10, 64)
	if err != nil || start < 0 {
		return 0, false
	}
	end, err := strconv.ParseInt(rangeParts[1], 10, 64)
	if err != nil || end < start {
		return 0, false
	}
	if rangeAndTotal[1] != "*" {
		total, err := strconv.ParseInt(rangeAndTotal[1], 10, 64)
		if err != nil || total <= end {
			return 0, false
		}
	}
	expectedLength := end - start + 1
	if expectedLength <= 0 || (contentLength >= 0 && expectedLength != contentLength) {
		return 0, false
	}
	return expectedLength, true
}

func copyAnonymousImageResponseHeaders(dst, src http.Header) {
	for _, name := range []string{"Content-Type", "ETag", "Last-Modified", "Accept-Ranges", "Content-Range", "Content-Disposition"} {
		for _, value := range src.Values(name) {
			if name == "Content-Disposition" && (strings.ContainsAny(value, "\r\n") || strings.Contains(strings.ToLower(value), "filename*=")) {
				continue
			}
			dst.Add(name, value)
		}
	}
	if value := src.Get("Content-Length"); value != "" {
		dst.Set("Content-Length", value)
	}
}

func writeAnonymousImageError(w http.ResponseWriter, status int) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Del("Content-Length")
	http.Error(w, http.StatusText(status), status)
}

func writeAnonymousImageReadError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	if isTimeoutError(err) {
		status = http.StatusGatewayTimeout
	}
	writeAnonymousImageError(w, status)
}
