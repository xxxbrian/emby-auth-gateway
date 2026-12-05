package gateway

import (
	"context"
	"net/http"
	"time"
)

func (s *Server) clearMediaWriteDeadlineNow(ex *proxyExchange, resp *http.Response) {
	if err := http.NewResponseController(ex.w).SetWriteDeadline(time.Time{}); err != nil && s.mediaDeadlineWarning.CompareAndSwap(false, true) {
		ex.audit(ex.r.Context(), "media_write_deadline_clear_failed", "unable to clear media stream write deadline", resp.StatusCode)
	}
}

// interruptMediaIO expires the writer and closes a synchronous source on
// cancellation. Returning from cleanup joins a running callback before the
// handler can give the response writer back to net/http.
func interruptMediaIO(ctx context.Context, w http.ResponseWriter, source *onceReadCloser) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now())
		if source != nil {
			_ = source.Close()
		}
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}
