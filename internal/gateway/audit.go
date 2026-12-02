package gateway

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

func (s *Server) auditForRequest(r *http.Request, rel, event, message string, status int) AuditLog {
	entry := AuditLog{Event: event, Message: message, RemoteIP: s.clientIP(r), Method: r.Method, Path: rel, Status: status}
	if token := ExtractToken(r); token != "" {
		if session, err := s.store.FindSessionByTokenHash(r.Context(), HashToken(token)); err == nil && session != nil {
			entry.GatewayUserID = session.GatewayUserID
			entry.SyntheticUserID = session.SyntheticUserID
		}
	}
	return entry
}

func (s *Server) audit(ctx context.Context, entry AuditLog) {
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now().UTC()
	}
	_ = s.store.RecordAudit(ctx, entry)
}

func (s *Server) auditBackendTokenRefresh(r *http.Request, rel string, session *Session, event, message string, status int) {
	s.audit(r.Context(), AuditLog{GatewayUserID: session.GatewayUserID, SyntheticUserID: session.SyntheticUserID, Event: event, Message: message, RemoteIP: s.clientIP(r), Method: r.Method, Path: rel, Status: status})
	s.emitBackendAuthRefresh(session, event, status)
}

// auditBackendTokenRefreshFailure records only confirmed refresh failures from
// a live parent request. Caller cancellation is not evidence of auth failure.
func (s *Server) auditBackendTokenRefreshFailure(ctx context.Context, r *http.Request, rel string, session *Session, confirmed bool, err error, message string) {
	if !shouldReportBackendAuthRefreshFailure(ctx, confirmed, err) {
		return
	}
	s.auditBackendTokenRefresh(r, rel, session, "backend_token_refresh_failure", message, http.StatusUnauthorized)
}

func shouldReportBackendAuthRefreshFailure(ctx context.Context, confirmed bool, err error) bool {
	if !confirmed || err == nil || errors.Is(err, ErrUnauthorized) {
		return false
	}
	return ctx == nil || ctx.Err() == nil
}

// emitBackendAuthRefresh observes explicit managed-backend token refresh outcomes.
// Success marks telemetry auth healthy; confirmed failure marks failing with refresh_failed.
func (s *Server) emitBackendAuthRefresh(session *Session, event string, status int) {
	ev := observe.Event{
		Kind:        observe.KindUpstreamAuthRefresh,
		StatusClass: observe.StatusClassOf(status),
		UserID:      sessionGatewayUserID(session),
		Username:    sessionUsername(session),
		SessionID:   sessionTokenHash(session),
		Device:      sessionDevice(session),
	}
	switch event {
	case "backend_token_refresh":
		ev.Outcome = observe.OutcomeOK
	case "backend_token_refresh_failure":
		ev.Outcome = observe.OutcomeError
		ev.ErrorKind = telemetry.AuthErrorRefreshFailed
	default:
		return
	}
	s.emit(ev)
}

// emitAuthUnavailable records a confirmed Ensure failure (not request cancellation).
func (s *Server) emitAuthUnavailable(session *Session) {
	s.emit(observe.Event{
		Kind:      observe.KindUpstreamAuthRefresh,
		Outcome:   observe.OutcomeError,
		ErrorKind: telemetry.AuthErrorAuthUnavailable,
		UserID:    sessionGatewayUserID(session),
		Username:  sessionUsername(session),
		SessionID: sessionTokenHash(session),
		Device:    sessionDevice(session),
	})
}

func sessionGatewayUserID(session *Session) string {
	if session == nil {
		return ""
	}
	return session.GatewayUserID
}

func sessionSyntheticUserID(session *Session) string {
	if session == nil {
		return ""
	}
	return session.SyntheticUserID
}

func sessionUsername(session *Session) string {
	if session == nil {
		return ""
	}
	return session.GatewayUsername
}

func sessionTokenHash(session *Session) string {
	if session == nil {
		return ""
	}
	return session.GatewayTokenHash
}

func sessionDevice(session *Session) string {
	if session == nil {
		return ""
	}
	return session.Device
}
