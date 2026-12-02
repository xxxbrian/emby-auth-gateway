package gateway

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (s *Server) writeProxyResponseWithSnapshot(w http.ResponseWriter, r *http.Request, rel string, resp *http.Response, session *Session, upstream upstreamRequestSnapshot, gatewayToken, publicGatewayBase string) {
	ct := resp.Header.Get("Content-Type")
	cookieRoute := resourceRouteFromContext(r)
	if !responseAllowsBody(r.Method, resp.StatusCode) {
		if cookieRoute != resourceRouteNone {
			w.Header().Del("Cache-Control")
		}
		copyResponseHeadersWithSnapshot(w.Header(), resp.Header, rel, session, upstream, gatewayToken, publicGatewayBase, s.cfg.GatewayServerID)
		applyResourceCachePolicy(w.Header(), cookieRoute, resp.StatusCode)
		setContentLength(w.Header(), resp.ContentLength)
		w.WriteHeader(resp.StatusCode)
		return
	}
	s.clearMediaWriteDeadline(w, r, rel, resp, session)
	if isImageContentType(ct) && resp.StatusCode >= 200 && resp.StatusCode < 300 && resp.ContentLength == 0 {
		s.rejectInvalidImageResponse(w, r, rel, session, "backend returned an empty image")
		return
	}

	if cookieRoute != resourceRouteNone {
		w.Header().Del("Cache-Control")
	}
	copyResponseHeadersWithSnapshot(w.Header(), resp.Header, rel, session, upstream, gatewayToken, publicGatewayBase, s.cfg.GatewayServerID)
	applyResourceCachePolicy(w.Header(), cookieRoute, resp.StatusCode)
	if isM3U8ContentType(ct) || strings.HasSuffix(strings.ToLower(resp.Request.URL.Path), ".m3u8") {
		readStarted := time.Now()
		data, err := readLimited(resp.Body, proxyM3U8Limit)
		if err != nil {
			s.handlePreHeaderProxyFailure(w, r, rel, session, err, proxyFailureDetails{Event: "proxy_read_failed", AuditMessage: "backend response read failed", ClientBody: "response read failed", FallbackKind: "upstream_read_error", Duration: time.Since(readStarted), UpstreamStatus: resp.StatusCode})
			return
		}
		if s.meter != nil && len(data) > 0 {
			s.meter.AddIngress(int64(len(data)))
		}
		rewritten := rewriteM3U8WithSnapshot(data, rel, session, upstream, gatewayToken, publicGatewayBase, s.cfg.GatewayServerID)
		w.Header().Del("Content-Length")
		w.WriteHeader(resp.StatusCode)
		_, _ = countEgressWrite(w, s.meter, nil, rewritten)
		return
	}

	if isMediaStreamResponse(r, rel, resp) {
		s.writeMediaResponseOrAbort(w, r, rel, resp, session)
		return
	}

	if isStreamingContentType(ct) {
		if isImageContentType(ct) {
			s.writeImageProxyResponse(w, r, rel, resp, session)
			return
		}
		s.writeMediaResponseOrAbort(w, r, rel, resp, session)
		return
	}
	if resp.StatusCode == http.StatusOK && strings.TrimSpace(ct) == "" {
		s.writeMissingContentTypeResponse(w, r, rel, resp, session, upstream, gatewayToken, publicGatewayBase)
		return
	}

	jsonContentType := isJSONContentType(ct)
	if jsonContentType || strings.TrimSpace(ct) == "" {
		readStarted := time.Now()
		data, err := readLimited(resp.Body, proxyJSONLimit)
		if err != nil {
			s.handlePreHeaderProxyFailure(w, r, rel, session, err, proxyFailureDetails{Event: "proxy_read_failed", AuditMessage: "backend response read failed", ClientBody: "response read failed", FallbackKind: "upstream_read_error", Duration: time.Since(readStarted), UpstreamStatus: resp.StatusCode})
			return
		}
		if (jsonContentType || looksLikeJSON(data)) && s.tryWriteProxyJSON(w, r, rel, resp, session, upstream, gatewayToken, publicGatewayBase, data, readStarted) {
			return
		}
		if s.meter != nil && len(data) > 0 {
			s.meter.AddIngress(int64(len(data)))
		}
		out := rewriteBytesWithSnapshot(data, session, upstream, gatewayToken, publicGatewayBase, s.cfg.GatewayServerID)
		w.WriteHeader(resp.StatusCode)
		_, _ = countEgressWrite(w, s.meter, nil, out)
		return
	}

	setContentLength(w.Header(), resp.ContentLength)
	w.WriteHeader(resp.StatusCode)
	s.copyProxyBodyOrAbort(w, r, rel, resp.Body, session)
}

func (s *Server) copyProxyBodyOrAbort(w http.ResponseWriter, r *http.Request, rel string, body io.Reader, session *Session) {
	// Count generic proxied body bytes as live forwarded traffic.
	dst := newCountedWriter(w, s.meter, nil)
	src := newCountedReader(body, s.meter, nil)
	if _, err := io.Copy(dst, src); err != nil {
		s.abortProxyBody(r, rel, session, err)
	}
}

func (s *Server) abortProxyBody(r *http.Request, rel string, session *Session, err error) {
	if s.meter != nil {
		s.meter.NoteError()
	}
	s.audit(r.Context(), AuditLog{GatewayUserID: sessionGatewayUserID(session), SyntheticUserID: sessionSyntheticUserID(session), Event: "proxy_read_failed", Message: err.Error(), RemoteIP: s.clientIP(r), Method: r.Method, Path: rel, Status: http.StatusBadGateway})
	panic(http.ErrAbortHandler)
}

func setContentLength(header http.Header, length int64) {
	if length >= 0 {
		header.Set("Content-Length", strconv.FormatInt(length, 10))
	}
}

func responseAllowsBody(method string, status int) bool {
	if method == http.MethodHead {
		return false
	}
	return status >= 200 && status != http.StatusNoContent && status != http.StatusResetContent && status != http.StatusNotModified
}
