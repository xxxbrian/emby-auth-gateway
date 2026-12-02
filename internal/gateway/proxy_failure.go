package gateway

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

type proxyFailureClass int

const (
	proxyFailureCanceled proxyFailureClass = iota
	proxyFailureTimeout
	proxyFailureOther
)

type proxyFailureDetails struct {
	Event          string
	AuditMessage   string
	ClientBody     string
	FallbackKind   string
	Duration       time.Duration
	UpstreamStatus int
}

func classifyProxyFailure(ctx context.Context, err error) proxyFailureClass {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return proxyFailureCanceled
	}
	if errors.Is(err, context.DeadlineExceeded) || isTimeoutError(err) {
		return proxyFailureTimeout
	}
	return proxyFailureOther
}

func (s *Server) handlePreHeaderProxyFailure(w http.ResponseWriter, r *http.Request, rel string, session *Session, err error, details proxyFailureDetails) {
	class := classifyProxyFailure(r.Context(), err)
	if class == proxyFailureCanceled {
		clear(w.Header())
		panic(http.ErrAbortHandler)
	}
	status := http.StatusBadGateway
	errorKind := details.FallbackKind
	if class == proxyFailureTimeout {
		status = http.StatusGatewayTimeout
		errorKind = "upstream_timeout"
	}
	setProxyFailureCachePolicy(w.Header(), r, status)
	s.audit(r.Context(), AuditLog{
		GatewayUserID:     sessionGatewayUserID(session),
		SyntheticUserID:   sessionSyntheticUserID(session),
		Event:             details.Event,
		Message:           details.AuditMessage,
		RemoteIP:          s.clientIP(r),
		Method:            r.Method,
		Path:              rel,
		Status:            status,
		ErrorKind:         errorKind,
		Direction:         mediaDirectionUpstream,
		BytesTransferred:  0,
		DurationMS:        int(details.Duration.Milliseconds()),
		UpstreamStatus:    details.UpstreamStatus,
		ResponseCommitted: false,
	})
	http.Error(w, details.ClientBody, status)
}

func setProxyFailureCachePolicy(header http.Header, r *http.Request, status int) {
	if kind := resourceRouteFromContext(r); kind != resourceRouteNone {
		applyResourceCachePolicy(header, kind, status)
	} else {
		header.Set("Cache-Control", "no-store")
	}
}

func (s *Server) writeProxyReadFailure(w http.ResponseWriter, r *http.Request, rel string, session *Session, err error, started time.Time, status int) {
	s.handlePreHeaderProxyFailure(w, r, rel, session, err, proxyFailureDetails{Event: "proxy_read_failed", AuditMessage: "backend response read failed", ClientBody: "response read failed", FallbackKind: "upstream_read_error", Duration: time.Since(started), UpstreamStatus: status})
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func closeResponseOnError(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	return resp.StatusCode
}

type upgradeResponseWriter struct {
	http.ResponseWriter
	informationalHeader http.Header
	finalResponse       atomic.Bool
	hijacked            atomic.Bool
}

func (w *upgradeResponseWriter) Header() http.Header {
	if w.hijacked.Load() {
		return w.ResponseWriter.Header()
	}
	if w.informationalHeader == nil {
		w.informationalHeader = make(http.Header)
	}
	return w.informationalHeader
}

func (w *upgradeResponseWriter) WriteHeader(status int) {
	if status < http.StatusOK && status != http.StatusSwitchingProtocols {
		return
	}
	w.finalResponse.Store(true)
	w.ResponseWriter.WriteHeader(status)
}

func (w *upgradeResponseWriter) Write(p []byte) (int, error) {
	w.finalResponse.Store(true)
	return w.ResponseWriter.Write(p)
}

func (w *upgradeResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, readWriter, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.hijacked.Store(true)
	}
	return conn, readWriter, err
}

func (w *upgradeResponseWriter) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *upgradeResponseWriter) FlushError() error {
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *upgradeResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *upgradeResponseWriter) Push(target string, options *http.PushOptions) error {
	pusher, ok := w.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return pusher.Push(target, options)
}
