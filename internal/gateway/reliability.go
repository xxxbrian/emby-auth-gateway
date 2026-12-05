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
func (s *Server) noteUserDataWriteFailure(ex *proxyExchange, err error) {
	r := ex.r
	if r == nil || r.Context().Err() != nil {
		return
	}
	s.emitReliability(observe.ReliabilityUserdataWrite, ex.session)
	entry := ex.auditEntry("userdata_write_failure", "user data save failed: "+errorMessage(err), http.StatusInternalServerError)
	entry.ErrorKind = observe.ReliabilityUserdataWrite
	s.audit(context.WithoutCancel(r.Context()), entry)
}

// noteOverlayFailure records that gateway-local UserData could not be loaded
// for a proxied response, which was then served without the local overlay.
func (s *Server) noteOverlayFailure(ctx context.Context, ex *proxyExchange, err error) {
	if ctx.Err() != nil {
		return
	}
	s.emitReliability(observe.ReliabilityOverlay, ex.session)
	now := time.Now().UTC()
	last := s.overlayAuditAt.Load()
	if last != 0 && now.Sub(time.Unix(0, last)) < overlayAuditInterval {
		return
	}
	if !s.overlayAuditAt.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	entry := ex.auditEntry("overlay_failure", "user data overlay failed: "+errorMessage(err), 0)
	entry.ErrorKind = observe.ReliabilityOverlay
	entry.CreatedAt = now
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
