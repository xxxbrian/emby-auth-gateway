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

func (s *Server) handlePreHeaderProxyFailure(ex *proxyExchange, err error, details proxyFailureDetails) {
	w, r := ex.w, ex.r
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
	setProxyFailureCachePolicy(w.Header(), ex.route.cookieRoute, status)
	entry := ex.auditEntry(details.Event, details.AuditMessage, status)
	entry.ErrorKind = errorKind
	entry.Direction = mediaDirectionUpstream
	entry.DurationMS = int(details.Duration.Milliseconds())
	entry.UpstreamStatus = details.UpstreamStatus
	s.audit(r.Context(), entry)
	http.Error(w, details.ClientBody, status)
}

func setProxyFailureCachePolicy(header http.Header, kind resourceRouteKind, status int) {
	if kind != resourceRouteNone {
		applyResourceCachePolicy(header, kind, status)
	} else {
		header.Set("Cache-Control", "no-store")
	}
}

func (s *Server) writeProxyReadFailure(ex *proxyExchange, err error, started time.Time, status int) {
	s.handlePreHeaderProxyFailure(ex, err, proxyFailureDetails{Event: "proxy_read_failed", AuditMessage: "backend response read failed", ClientBody: "response read failed", FallbackKind: "upstream_read_error", Duration: time.Since(started), UpstreamStatus: status})
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

type upgradeResponseWriter struct {
	http.ResponseWriter
	ctx                 context.Context // upgrade request lifetime, required by Hijack
	stopDeadline        func() bool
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
		// ReverseProxy closes the backend on cancellation. Interrupt a blocked
		// client write too, leaving ownership of both connections with the proxy.
		w.stopDeadline = context.AfterFunc(w.ctx, func() { _ = conn.SetDeadline(time.Now()) })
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
