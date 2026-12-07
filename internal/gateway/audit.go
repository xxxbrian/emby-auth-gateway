package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
)

func (ex *proxyExchange) redactAuditPath(path string) string {
	token := ex.clientToken
	if token == "" && ex.r != nil {
		token = ExtractToken(ex.r)
		if token == "" {
			token, _, _ = resourceCookieToken(ex.r, ex.route.cookieRoute)
		}
	}
	return redactAuditPath(path, token)
}

func redactAuditPath(path, token string) string {
	if token != "" {
		return strings.ReplaceAll(path, token, "[redacted]")
	}
	return path
}

func (s *Server) audit(ctx context.Context, entry domain.AuditLog) {
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now().UTC()
	}
	entry.RemoteIP = boundedAuditText(entry.RemoteIP, 80)
	entry.Method = boundedAuditText(entry.Method, 32)
	entry.Path = boundedAuditText(entry.Path, 512)
	entry.Message = boundedAuditText(entry.Message, 1024)
	_ = s.audits.RecordAudit(ctx, entry)
}

func boundedAuditText(value string, limit int) string {
	if len(value) > limit {
		for limit > 0 && !utf8.RuneStart(value[limit]) {
			limit--
		}
		value = value[:limit]
	}
	return strings.Clone(strings.ToValidUTF8(value, ""))
}

func (s *Server) auditBackendTokenRefresh(ex *proxyExchange, pathOverride, event, message string, status int) {
	entry := ex.auditEntry(event, message, status)
	if pathOverride != "" {
		entry.Path = ex.redactAuditPath(pathOverride)
		if decoded, err := url.PathUnescape(pathOverride); err == nil && decoded != pathOverride {
			if redacted := ex.redactAuditPath(decoded); redacted != decoded {
				entry.Path = redacted
			}
		}
	}
	s.audit(ex.r.Context(), entry)
	s.emitBackendAuthRefresh(ex.session, event, status)
}

// auditBackendTokenRefreshFailure records only confirmed refresh failures from
// a live parent request. Caller cancellation is not evidence of auth failure.
func (s *Server) auditBackendTokenRefreshFailure(ctx context.Context, ex *proxyExchange, pathOverride string, confirmed bool, err error, message string) {
	if !shouldReportBackendAuthRefreshFailure(ctx, confirmed, err) {
		return
	}
	s.auditBackendTokenRefresh(ex, pathOverride, "backend_token_refresh_failure", message, http.StatusUnauthorized)
}

func shouldReportBackendAuthRefreshFailure(ctx context.Context, confirmed bool, err error) bool {
	if !confirmed || err == nil || errors.Is(err, domain.ErrUnauthorized) {
		return false
	}
	return ctx == nil || ctx.Err() == nil
}

// emitBackendAuthRefresh observes explicit managed-backend token refresh outcomes.
// Success marks telemetry auth healthy; confirmed failure marks failing with refresh_failed.
func (s *Server) emitBackendAuthRefresh(session *domain.Session, event string, status int) {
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
func (s *Server) emitAuthUnavailable(session *domain.Session) {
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

func sessionGatewayUserID(session *domain.Session) string {
	if session == nil {
		return ""
	}
	return session.GatewayUserID
}

func sessionSyntheticUserID(session *domain.Session) string {
	if session == nil {
		return ""
	}
	return session.SyntheticUserID
}

func sessionUsername(session *domain.Session) string {
	if session == nil {
		return ""
	}
	return session.GatewayUsername
}

func sessionTokenHash(session *domain.Session) string {
	if session == nil {
		return ""
	}
	return session.GatewayTokenHash
}

func sessionDevice(session *domain.Session) string {
	if session == nil {
		return ""
	}
	return session.Device
}
