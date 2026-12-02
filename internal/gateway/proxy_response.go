package gateway

import (
	"io"
	"net/http"
	"strconv"
	"time"
)

func (s *Server) writeProxyResponseWithSnapshot(w http.ResponseWriter, r *http.Request, rel string, resp *http.Response, session *Session, upstream upstreamRequestSnapshot, gatewayToken, publicGatewayBase string) {
	kind := classifyProxyResponse(r, rel, resp)
	if !responseAllowsBody(r.Method, resp.StatusCode) {
		if kind == proxyResponseSniff && !isMediaResourcePath(rel) {
			kind = proxyResponseRewrittenBytes
		}
		commitProxyResponseHeaders(w.Header(), r, resp, kind, rel, session, upstream, gatewayToken, publicGatewayBase, s.cfg.GatewayServerID)
		status := resp.StatusCode
		if kind.rewritesBody() {
			// The GET body would be rewritten and served whole: upstream
			// lengths and ranges do not apply.
			if status == http.StatusPartialContent || status == http.StatusRequestedRangeNotSatisfiable {
				status = http.StatusOK
			}
		} else if status != http.StatusNotModified && status != http.StatusNoContent {
			setContentLength(w.Header(), resp.ContentLength)
		}
		w.WriteHeader(status)
		return
	}
	if kind.isMedia() {
		s.clearMediaWriteDeadlineNow(w, r, rel, resp, session)
		commitProxyResponseHeaders(w.Header(), r, resp, kind, rel, session, upstream, gatewayToken, publicGatewayBase, s.cfg.GatewayServerID)
		s.writeMediaResponseOrAbort(w, r, rel, resp, session)
		return
	}
	if kind == proxyResponseScrubbedText {
		readStarted := time.Now()
		data, err := s.readScrubbedProxyText(resp, session, upstream)
		if err != nil {
			s.handlePreHeaderProxyFailure(w, r, rel, session, err, proxyFailureDetails{Event: "proxy_read_failed", AuditMessage: "backend text response could not be safely scrubbed", ClientBody: "response read failed", FallbackKind: "upstream_read_error", Duration: time.Since(readStarted), UpstreamStatus: resp.StatusCode})
			return
		}
		commitProxyResponseHeaders(w.Header(), r, resp, kind, rel, session, upstream, gatewayToken, publicGatewayBase, s.cfg.GatewayServerID)
		w.WriteHeader(resp.StatusCode)
		_, _ = countEgressWrite(w, s.meter, nil, data)
		return
	}

	if kind == proxyResponseImage {
		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices && resp.ContentLength == 0 {
			s.rejectInvalidImageResponse(w, r, rel, session, "backend returned an empty image")
			return
		}
		s.writeImageProxyResponse(w, r, rel, resp, session, upstream, gatewayToken, publicGatewayBase)
		return
	}

	if kind == proxyResponseM3U8 {
		readStarted := time.Now()
		data, err := decodeRewritableBody(resp, proxyM3U8Limit)
		if err != nil {
			s.handlePreHeaderProxyFailure(w, r, rel, session, err, proxyFailureDetails{Event: "proxy_read_failed", AuditMessage: "backend response read failed", ClientBody: "response read failed", FallbackKind: "upstream_read_error", Duration: time.Since(readStarted), UpstreamStatus: resp.StatusCode})
			return
		}
		if s.meter != nil && len(data) > 0 {
			s.meter.AddIngress(int64(len(data)))
		}
		rewritten := rewriteM3U8WithSnapshot(data, rel, session, upstream, gatewayToken, publicGatewayBase, s.cfg.GatewayServerID)
		commitProxyResponseHeaders(w.Header(), r, resp, kind, rel, session, upstream, gatewayToken, publicGatewayBase, s.cfg.GatewayServerID)
		w.WriteHeader(resp.StatusCode)
		_, _ = countEgressWrite(w, s.meter, nil, rewritten)
		return
	}

	if kind == proxyResponseSniff {
		s.writeMissingContentTypeResponse(w, r, rel, resp, session, upstream, gatewayToken, publicGatewayBase)
		return
	}

	if kind == proxyResponseJSON || kind == proxyResponseRewrittenBytes {
		readStarted := time.Now()
		data, err := decodeRewritableBody(resp, proxyJSONLimit)
		if err != nil {
			s.handlePreHeaderProxyFailure(w, r, rel, session, err, proxyFailureDetails{Event: "proxy_read_failed", AuditMessage: "backend response read failed", ClientBody: "response read failed", FallbackKind: "upstream_read_error", Duration: time.Since(readStarted), UpstreamStatus: resp.StatusCode})
			return
		}
		if (kind == proxyResponseJSON || looksLikeJSON(data)) && s.tryWriteProxyJSON(w, r, rel, resp, session, upstream, gatewayToken, publicGatewayBase, data, readStarted) {
			return
		}
		if s.meter != nil && len(data) > 0 {
			s.meter.AddIngress(int64(len(data)))
		}
		out := rewriteBytesWithSnapshot(data, session, upstream, gatewayToken, publicGatewayBase, s.cfg.GatewayServerID)
		commitProxyResponseHeaders(w.Header(), r, resp, proxyResponseRewrittenBytes, rel, session, upstream, gatewayToken, publicGatewayBase, s.cfg.GatewayServerID)
		w.WriteHeader(resp.StatusCode)
		_, _ = countEgressWrite(w, s.meter, nil, out)
		return
	}

	commitProxyResponseHeaders(w.Header(), r, resp, kind, rel, session, upstream, gatewayToken, publicGatewayBase, s.cfg.GatewayServerID)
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
