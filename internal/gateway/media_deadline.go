package gateway

import (
	"net/http"
	"time"
)

func (s *Server) clearMediaWriteDeadlineNow(w http.ResponseWriter, r *http.Request, rel string, resp *http.Response, session *Session) {
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil && s.mediaDeadlineWarning.CompareAndSwap(false, true) {
		s.audit(r.Context(), AuditLog{
			GatewayUserID:   sessionGatewayUserID(session),
			SyntheticUserID: sessionSyntheticUserID(session),
			Event:           "media_write_deadline_clear_failed",
			Message:         "unable to clear media stream write deadline",
			RemoteIP:        s.clientIP(r),
			Method:          r.Method,
			Path:            rel,
			Status:          resp.StatusCode,
		})
	}
}
