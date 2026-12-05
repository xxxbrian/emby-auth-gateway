package gateway

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"
)

func (s *Server) writeProxyResponse(ex *proxyExchange, resp *http.Response, kind proxyResponseKind) {
	w, r, rel := ex.w, ex.r, ex.route.rel
	commit := func() {
		commitProxyResponseHeaders(ex, resp, kind)
	}
	if !responseAllowsBody(r.Method, resp.StatusCode) {
		commit()
		status := resp.StatusCode
		if kind.rewritesBody() {
			// The representation a GET would send is negotiable even though
			// HEAD itself carries no body bytes.
			mergeVaryTokens(w.Header(), "Accept-Encoding")
			if status == http.StatusPartialContent ||
				(status == http.StatusRequestedRangeNotSatisfiable && shouldIgnoreUnsatisfiedRange(rel, kind, resp)) {
				status = http.StatusOK
			}
		} else if status != http.StatusNotModified && status != http.StatusNoContent {
			setContentLength(w.Header(), resp.ContentLength)
		}
		w.WriteHeader(status)
		return
	}

	if kind == proxyResponseMedia {
		s.writeMediaResponseOrAbort(ex, mediaResponse{
			response: resp, length: resp.ContentLength, kind: kind,
		})
		return
	}
	if kind == proxyResponseScrubbedText {
		readStarted := time.Now()
		data, err := s.readScrubbedProxyText(ex, resp)
		if err != nil {
			s.handlePreHeaderProxyFailure(ex, err, proxyFailureDetails{Event: "proxy_read_failed", AuditMessage: "backend text response could not be safely scrubbed", ClientBody: "response read failed", FallbackKind: "upstream_read_error", Duration: time.Since(readStarted), UpstreamStatus: resp.StatusCode})
			return
		}
		s.writeRewrittenRepresentation(ex, resp, data, commit)
		return
	}

	if kind == proxyResponseImage {
		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices && resp.ContentLength == 0 {
			s.rejectInvalidImageResponse(ex, "backend returned an empty image")
			return
		}
		s.writeImageProxyResponse(ex, resp, commit)
		return
	}
	if kind == proxyResponseSniff {
		s.writeMissingContentTypeResponse(ex, resp)
		return
	}
	if kind.rewritesBody() {
		readStarted := time.Now()
		limit := int64(proxyJSONLimit)
		if kind == proxyResponseM3U8 {
			limit = proxyM3U8Limit
		}
		data, err := decodeRewritableBody(resp, limit)
		if err != nil {
			s.writeProxyReadFailure(ex, err, readStarted, resp.StatusCode)
			return
		}
		if kind != proxyResponseM3U8 && (kind == proxyResponseJSON || looksLikeJSON(data)) &&
			s.tryWriteProxyJSON(ex, resp, data, readStarted) {
			return
		}
		if s.meter != nil && len(data) > 0 {
			s.meter.AddIngress(int64(len(data)))
		}
		rw := ex.responseRewriter()
		var out []byte
		if kind == proxyResponseM3U8 {
			out = rw.rewriteM3U8(data, ex.route.escapedRel)
		} else {
			out, err = rw.scrubCredentialBytes(data)
			if err != nil {
				s.handlePreHeaderProxyFailure(ex, err, proxyFailureDetails{Event: "proxy_read_failed", AuditMessage: "backend response could not be safely scrubbed", ClientBody: "response read failed", FallbackKind: "upstream_read_error", Duration: time.Since(readStarted), UpstreamStatus: resp.StatusCode})
				return
			}
		}
		s.writeRewrittenRepresentation(ex, resp, out, commit)
		return
	}

	commit()
	setContentLength(w.Header(), resp.ContentLength)
	w.WriteHeader(resp.StatusCode)
	s.copyProxyBodyOrAbort(ex, resp.Body)
}

func (s *Server) copyProxyBodyOrAbort(ex *proxyExchange, body io.Reader) {
	// Count generic proxied body bytes as live forwarded traffic.
	dst := proxyDownstreamWriter{newCountedWriter(ex.w, s.meter, nil)}
	src := newCountedReader(body, s.meter, nil)
	if _, err := io.Copy(dst, src); err != nil || ex.r.Context().Err() != nil {
		s.abortProxyBody(ex, err)
	}
}

func (s *Server) abortProxyBody(ex *proxyExchange, err error) {
	ctx := ex.r.Context()
	var writeErr *proxyDownstreamError
	if ctx.Err() != nil || errors.As(err, &writeErr) {
		panic(http.ErrAbortHandler)
	}
	if s.meter != nil {
		s.meter.NoteError()
	}
	message := "backend response read failed"
	if errors.Is(err, errInvalidImageBody) {
		message = errInvalidImageBody.Error()
	}
	ex.audit(ctx, "proxy_read_failed", message, http.StatusBadGateway)
	panic(http.ErrAbortHandler)
}

type proxyDownstreamError struct{ error }

type proxyDownstreamWriter struct{ io.Writer }

func (w proxyDownstreamWriter) Write(data []byte) (int, error) {
	n, err := w.Writer.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return n, &proxyDownstreamError{err}
	}
	return n, nil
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
