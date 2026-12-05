package gateway

import (
	"context"
	"net/http"
	"net/url"
)

// proxyExchange owns per-request state for one gateway request across routing,
// authentication, upstream dispatch, rewriting, response writing, and audits.
// I/O and store methods still accept context.Context explicitly.
type proxyExchange struct {
	server *Server
	w      http.ResponseWriter
	r      *http.Request
	route  proxyRoute

	session             *Session
	clientToken         string
	cookieAuthenticated bool
	upstream            upstreamRequestSnapshot
	publicBase          string
	publicBaseSet       bool

	playbackOptions   *playbackOptions
	subtitlesFiltered bool
	mediaSource       string
}

// proxyRewriter carries the immutable identity projection used to rewrite one
// upstream response, header, playlist, or derived media reference.
type proxyRewriter struct {
	session     *Session
	upstream    upstreamRequestSnapshot
	clientToken string
	publicBase  string
	serverID    string
}

func (s *Server) newProxyExchange(w http.ResponseWriter, r *http.Request, route proxyRoute) *proxyExchange {
	return &proxyExchange{server: s, w: w, r: r, route: route}
}

func (ex *proxyExchange) setUpstream(up upstreamRequestSnapshot) {
	ex.upstream = up
	ex.mediaSource = MediaSourceRef(up.serverID, up.userID)
}

// forUpstream returns a shallow copy bound to up so local handlers rewriting
// payloads from distinct upstream snapshots do not mutate ex.upstream.
func (ex *proxyExchange) forUpstream(up upstreamRequestSnapshot) *proxyExchange {
	ex.publicGatewayBase()
	cp := *ex
	cp.setUpstream(up)
	return &cp
}

func (ex *proxyExchange) isWebSocketUpgrade() bool { return ex.route.kind == routeWebSocketUpgrade }
func (ex *proxyExchange) isPlaybackInfo() bool     { return ex.route.kind == routePlaybackInfo }

// responseToken is empty for resource-cookie requests so rewritten payloads
// and headers never echo the HttpOnly cookie credential back into URLs or JSON.
func (ex *proxyExchange) responseToken() string {
	if ex.cookieAuthenticated {
		return ""
	}
	return ex.clientToken
}

func (ex *proxyExchange) publicGatewayBase() string {
	if ex.publicBaseSet {
		return ex.publicBase
	}
	if ex.server != nil {
		if ex.r != nil {
			ex.publicBase = ex.server.gatewayBaseForRequest(ex.r)
		} else {
			ex.publicBase = ex.server.publicGatewayBase()
		}
	}
	ex.publicBaseSet = true
	return ex.publicBase
}

func (ex *proxyExchange) rewriter() proxyRewriter { return ex.rewriterWithToken(ex.clientToken) }
func (ex *proxyExchange) responseRewriter() proxyRewriter {
	return ex.rewriterWithToken(ex.responseToken())
}

func (ex *proxyExchange) rewriterWithToken(token string) proxyRewriter {
	serverID := ""
	if ex.server != nil {
		serverID = ex.server.cfg.GatewayServerID
	}
	return proxyRewriter{session: ex.session, upstream: ex.upstream, clientToken: token, publicBase: ex.publicGatewayBase(), serverID: serverID}
}

func (ex *proxyExchange) proxyURL(up upstreamRequestSnapshot) (*url.URL, error) {
	rawQuery := ""
	if ex.r != nil && ex.r.URL != nil {
		rawQuery = ex.r.URL.RawQuery
	}
	return ex.server.proxyURL(up, ex.session, ex.route.escapedRel, rawQuery, ex.clientToken)
}

func (ex *proxyExchange) refreshAudit(when, pathOverride string) *refreshAudit {
	return &refreshAudit{ex: ex, when: when, path: pathOverride}
}

func (ex *proxyExchange) auditEntry(event, message string, status int) AuditLog {
	entry := AuditLog{
		GatewayUserID: sessionGatewayUserID(ex.session), SyntheticUserID: sessionSyntheticUserID(ex.session),
		Event: event, Message: message, Path: ex.route.rel, Status: status,
	}
	if ex.r != nil {
		entry.Method = ex.r.Method
		if ex.server != nil {
			entry.RemoteIP = ex.server.clientIP(ex.r)
		}
	}
	return entry
}

func (ex *proxyExchange) audit(ctx context.Context, event, message string, status int) {
	if ex.server != nil {
		ex.server.audit(ctx, ex.auditEntry(event, message, status))
	}
}

func (ex *proxyExchange) pathPolicyAuditEntry(ctx context.Context, event, message string, status int) AuditLog {
	entry := ex.auditEntry(event, message, status)
	if ex.session == nil && ex.server != nil && ex.r != nil {
		if token := ExtractToken(ex.r); token != "" {
			if session, err := ex.server.store.FindSessionByTokenHash(ctx, HashToken(token)); err == nil && session != nil {
				entry.GatewayUserID, entry.SyntheticUserID = session.GatewayUserID, session.SyntheticUserID
			}
		}
	}
	return entry
}
