package gateway

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/routepolicy"
)

// webSubtitleScope shares verified authorization inside one subtitle
// projection. A PlaybackInfo response can carry several MediaSources with
// dozens of tracks, and each one otherwise repeats the session lookup, the
// runtime load and the routing rules.
//
// Nothing here outlives the request. Worker source access and caption delivery
// run their own checks, so a rotated or revoked credential, a denied delivery
// path or an upstream generation change still blocks an artifact that exists.
type webSubtitleScope struct {
	server  *Server
	session Session
	mu      sync.Mutex
	runtime *UpstreamRuntime
	rules   []RouteRule
	// checked and valid cache the session read for this projection only.
	checked, valid bool
}

func (s *Server) newWebSubtitleScope(session *Session) *webSubtitleScope {
	if s == nil || session == nil {
		return nil
	}
	return &webSubtitleScope{server: s, session: *session}
}

// authorized reports whether this projection may still use the captured
// upstream binding. The session is re-read so a revocation during the request
// is honored, and the runtime is loaded once per projection.
func (sc *webSubtitleScope) authorized(ctx context.Context, captured upstreamRequestSnapshot) bool {
	if sc == nil || ctx.Err() != nil {
		return false
	}
	if !sc.sessionValid(ctx) {
		return false
	}
	runtime, err := sc.loadRuntime(ctx)
	if err != nil {
		return false
	}
	current, err := upstreamRequestSnapshotFromRuntimeEndpoint(runtime, captured.endpointKey)
	return err == nil && sameSubtitleBinding(current, captured)
}

// allowsTrack checks one delivery path. The path check stays per track because
// each track has its own URL and therefore its own policy decision; the rules
// behind that decision are loaded once per projection.
func (sc *webSubtitleScope) allowsTrack(ctx context.Context, captured upstreamRequestSnapshot, path string) bool {
	if sc == nil || path == "" || ctx.Err() != nil {
		return false
	}
	decision, err := sc.server.store.CheckPathPolicy(ctx, http.MethodGet, path)
	if err != nil || !decision.Allowed {
		return false
	}
	current, err := sc.route(ctx, captured.endpointKey, path)
	return err == nil && sameSubtitleBinding(current, captured)
}

// sessionValid reads the session once per projection. A revocation between
// requests is honored because each request builds its own scope.
func (sc *webSubtitleScope) sessionValid(ctx context.Context) bool {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.checked {
		return sc.valid
	}
	session, err := sc.server.store.FindSessionByTokenHash(ctx, sc.session.GatewayTokenHash)
	sc.valid = err == nil && session != nil && session.Active(time.Now().UTC()) && session.GatewayUserID == sc.session.GatewayUserID
	sc.checked = true
	return sc.valid
}

func (sc *webSubtitleScope) loadRuntime(ctx context.Context) (*UpstreamRuntime, error) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.runtime != nil {
		return sc.runtime, nil
	}
	runtime, err := sc.server.store.LoadDefaultUpstreamRuntime(ctx)
	if err != nil {
		return nil, err
	}
	sc.runtime = runtime
	return runtime, nil
}

// route mirrors selectUpstreamSnapshot with the projection's cached rules. A
// stale rule that names a missing or disabled endpoint falls back to the
// default endpoint exactly as a per-request selection does.
func (sc *webSubtitleScope) route(ctx context.Context, endpointKey, path string) (upstreamRequestSnapshot, error) {
	runtime, err := sc.loadRuntime(ctx)
	if err != nil {
		return upstreamRequestSnapshot{}, err
	}
	sc.mu.Lock()
	rules := sc.rules
	sc.mu.Unlock()
	if rules == nil {
		if rules, err = sc.server.store.ListRouteRules(ctx); err != nil {
			return upstreamRequestSnapshot{}, err
		}
		if rules == nil {
			rules = []RouteRule{}
		}
		sc.mu.Lock()
		sc.rules = rules
		sc.mu.Unlock()
	}
	selected := ""
	if len(rules) > 0 {
		selected = routepolicy.Select(rules, routepolicy.Request{Method: http.MethodGet, Path: path, Transport: routepolicy.TransportHTTP})
		if selected != "" && runtime.Endpoints.EnabledByKey(selected) == nil {
			selected = ""
		}
	}
	return upstreamRequestSnapshotFromRuntimeEndpoint(runtime, selected)
}
