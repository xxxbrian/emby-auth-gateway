package gateway

import (
	"context"
	"net/http"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
)

// overlayAuditInterval bounds overlay-failure audit rows: a broken store
// degrades every list response, so the audit log keeps a sample while the
// reliability counter still counts every failure.
const overlayAuditInterval = 10 * time.Second

// noteUserDataWriteFailure records a failed gateway-local personal-state save
// (playback report, played/favorite/rating/hide, display preferences). A
// client that went away is not a gateway failure and is not recorded.
func (s *Server) noteUserDataWriteFailure(r *http.Request, rel string, session *Session, err error) {
	if r == nil || r.Context().Err() != nil {
		return
	}
	s.emitReliability(observe.ReliabilityUserdataWrite, session)
	s.audit(context.WithoutCancel(r.Context()), AuditLog{
		GatewayUserID:   sessionGatewayUserID(session),
		SyntheticUserID: sessionSyntheticUserID(session),
		Event:           "userdata_write_failure",
		Message:         "user data save failed: " + errorMessage(err),
		RemoteIP:        s.clientIP(r),
		Method:          r.Method,
		Path:            rel,
		Status:          http.StatusInternalServerError,
		ErrorKind:       observe.ReliabilityUserdataWrite,
	})
}

// noteOverlayFailure records that gateway-local UserData could not be loaded
// for a proxied response, which was then served without the local overlay.
func (s *Server) noteOverlayFailure(ctx context.Context, r *http.Request, session *Session, err error) {
	if ctx.Err() != nil {
		return
	}
	s.emitReliability(observe.ReliabilityOverlay, session)
	now := time.Now().UTC()
	last := s.overlayAuditAt.Load()
	if last != 0 && now.Sub(time.Unix(0, last)) < overlayAuditInterval {
		return
	}
	if !s.overlayAuditAt.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	entry := AuditLog{
		GatewayUserID:   sessionGatewayUserID(session),
		SyntheticUserID: sessionSyntheticUserID(session),
		Event:           "overlay_failure",
		Message:         "user data overlay failed: " + errorMessage(err),
		ErrorKind:       observe.ReliabilityOverlay,
		CreatedAt:       now,
	}
	if r != nil {
		entry.RemoteIP, entry.Method = s.clientIP(r), r.Method
		if rel, ok := s.relativePath(r.URL.Path); ok {
			entry.Path = rel
		}
	}
	s.audit(context.WithoutCancel(ctx), entry)
}

func (s *Server) emitReliability(kind string, session *Session) {
	s.emit(observe.Event{
		Kind:       observe.KindReliability,
		Outcome:    observe.OutcomeError,
		ErrorKind:  kind,
		RouteClass: observe.RouteUserdata,
		UserID:     sessionGatewayUserID(session),
		Username:   sessionUsername(session),
		SessionID:  sessionTokenHash(session),
		Device:     sessionDevice(session),
	})
}

func errorMessage(err error) string {
	if err == nil {
		return "unknown error"
	}
	return err.Error()
}
