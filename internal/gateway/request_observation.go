package gateway

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
)

// statusWriter remembers the final status a handler sent so the request can
// be counted once, with its outcome, when the handler finishes. It changes
// nothing about the response: writes, flushes, hijacks and deadlines all go
// to the wrapped writer (http.ResponseController follows Unwrap).
type statusWriter struct {
	http.ResponseWriter
	status   atomic.Int32
	hijacked atomic.Bool
}

func (w *statusWriter) WriteHeader(status int) {
	if status == http.StatusSwitchingProtocols || status >= http.StatusOK {
		w.status.CompareAndSwap(0, int32(status))
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	w.status.CompareAndSwap(0, http.StatusOK)
	return w.ResponseWriter.Write(p)
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.hijacked.Store(true)
	}
	return conn, rw, err
}

func (w *statusWriter) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *statusWriter) FlushError() error {
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// observeRequest serves r through next and emits one KindRequest with the
// final status class. A handler that does not return normally (an
// http.ErrAbortHandler panic after the response was committed, or any other
// panic) failed the response; it is an error unless the client had already
// gone away. The panic itself is never recovered here.
func (s *Server) observeRequest(w http.ResponseWriter, r *http.Request, next func(http.ResponseWriter, *http.Request)) {
	if s.emitter == nil {
		next(w, r)
		return
	}
	sw := &statusWriter{ResponseWriter: w}
	ctx := r.Context()
	returned := false
	defer func() { s.emitRequest(ctx, sw, returned) }()
	next(sw, r)
	returned = true
}

func (s *Server) emitRequest(ctx context.Context, sw *statusWriter, returned bool) {
	status := int(sw.status.Load())
	if sw.hijacked.Load() && status == 0 {
		status = http.StatusSwitchingProtocols
	}
	ev := observe.Event{Kind: observe.KindRequest, At: time.Now().UTC()}
	switch {
	case returned:
		if status == 0 {
			status = http.StatusOK // net/http sends 200 for an empty handler
		}
		ev.StatusClass = observe.StatusClassOf(status)
		ev.Outcome = observe.OutcomeOK
		if status >= http.StatusInternalServerError {
			ev.Outcome = observe.OutcomeError
		}
	case ctx.Err() != nil:
		ev.StatusClass = observe.StatusClassOf(status)
		ev.Outcome = observe.OutcomeCanceled
	default:
		ev.StatusClass = observe.Status0
		ev.Outcome = observe.OutcomeError
	}
	s.emit(ev)
}
