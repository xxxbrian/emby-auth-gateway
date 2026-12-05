package gateway

import (
	"net/http"
	"time"
)

func (s *Server) clearMediaWriteDeadlineNow(ex *proxyExchange, resp *http.Response) {
	if err := http.NewResponseController(ex.w).SetWriteDeadline(time.Time{}); err != nil && s.mediaDeadlineWarning.CompareAndSwap(false, true) {
		ex.audit(ex.r.Context(), "media_write_deadline_clear_failed", "unable to clear media stream write deadline", resp.StatusCode)
	}
}
