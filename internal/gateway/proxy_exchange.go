package gateway

import (
	"context"
	"io"
	"net/http"
	"net/url"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

// proxyExchange owns per-request state for one gateway request across routing,
// authentication, upstream dispatch, rewriting, response writing, and audits.
// I/O and store methods still accept context.Context explicitly.
type proxyExchange struct {
	server *Server
	w      http.ResponseWriter
	r      *http.Request
	route  proxyRoute

	session             *domain.Session
	clientToken         string
	cookieAuthenticated bool
	upstream            upstreamRequestSnapshot
	publicBase          string

	playbackOptions   *playbackOptions
	subtitlesFiltered bool
	mediaSource       string
	mediaGeneration   uint64
}

// proxyRewriter carries the immutable identity projection used to rewrite one
// upstream response, header, playlist, or derived media reference.
type proxyRewriter struct {
	session     *domain.Session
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
	if ex.publicBase == "" && ex.r != nil {
		ex.publicBase = ex.server.gatewayBaseForRequest(ex.r)
	}
	return ex.publicBase
}

func (ex *proxyExchange) rewriter() proxyRewriter { return ex.rewriterWithToken(ex.clientToken) }
func (ex *proxyExchange) responseRewriter() proxyRewriter {
	return ex.rewriterWithToken(ex.responseToken())
}

func (ex *proxyExchange) rewriterFor(up upstreamRequestSnapshot) proxyRewriter {
	rw := ex.rewriter()
	rw.upstream = up
	return rw
}

func (ex *proxyExchange) responseRewriterFor(up upstreamRequestSnapshot) proxyRewriter {
	rw := ex.responseRewriter()
	rw.upstream = up
	return rw
}

func (ex *proxyExchange) rewriterWithToken(token string) proxyRewriter {
	return proxyRewriter{session: ex.session, upstream: ex.upstream, clientToken: token, publicBase: ex.publicGatewayBase(), serverID: ex.server.cfg.GatewayServerID}
}

func (ex *proxyExchange) proxyURL(up upstreamRequestSnapshot) (*url.URL, error) {
	return ex.rewriterFor(up).proxyURL(ex.route.escapedRel, ex.r.URL.RawQuery)
}

func (ex *proxyExchange) rewriteRequestBody() (io.Reader, []byte, bool, error) {
	r := ex.r
	if r.Body == nil || r.Method == http.MethodGet || r.Method == http.MethodHead {
		return nil, nil, true, nil
	}
	contentType := r.Header.Get("Content-Type")
	if !isRewriteableContentType(contentType) {
		return r.Body, nil, false, nil
	}
	data, err := io.ReadAll(http.MaxBytesReader(nilResponseWriter{}, r.Body, 10<<20))
	if err != nil {
		return nil, nil, false, err
	}
	return ex.rewriter().rewriteRequestBodyData(contentType, ex.route, data), data, true, nil
}

func (ex *proxyExchange) refreshAudit(when, pathOverride string) *refreshAudit {
	return &refreshAudit{ex: ex, when: when, path: pathOverride}
}

func (ex *proxyExchange) auditEntry(event, message string, status int) domain.AuditLog {
	entry := domain.AuditLog{
		GatewayUserID: sessionGatewayUserID(ex.session), SyntheticUserID: sessionSyntheticUserID(ex.session),
		Event: event, Message: message, Path: ex.redactAuditPath(ex.route.rel), Status: status,
	}
	if ex.r != nil {
		entry.Method, entry.RemoteIP = ex.r.Method, ex.server.clientIP(ex.r)
	}
	return entry
}

func (ex *proxyExchange) audit(ctx context.Context, event, message string, status int) {
	ex.server.audit(ctx, ex.auditEntry(event, message, status))
}
