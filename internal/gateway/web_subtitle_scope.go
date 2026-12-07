package gateway

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/routepolicy"
)

// webSubtitleScope shares verified authorization inside one subtitle
// projection so a multi-source response reads the session, runtime and rules
// once. Nothing here outlives the request: workers, workers' source access and
// caption delivery run their own checks.
type webSubtitleScope struct {
	server  *Server
	session Session
	mu      sync.Mutex
	runtime *UpstreamRuntime
	// runtimeErr remembers a failed runtime load for this projection so a
	// denial cannot flip to an allowance later in the same response.
	runtimeErr error
	rules      []RouteRule
	rulesErr   error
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
	current, err := sc.route(ctx, path)
	return err == nil && sameSubtitleBinding(current, captured)
}

// sessionValid reads the session once per projection.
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

// loadRuntime loads the runtime once per projection. A failure is remembered
// too: retrying it would let an early source be denied and a later one allowed
// inside the same response.
func (sc *webSubtitleScope) loadRuntime(ctx context.Context) (*UpstreamRuntime, error) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.runtime != nil || sc.runtimeErr != nil {
		return sc.runtime, sc.runtimeErr
	}
	runtime, err := sc.server.store.LoadDefaultUpstreamRuntime(ctx)
	if err != nil {
		sc.runtimeErr = err
		return nil, err
	}
	sc.runtime = runtime
	return runtime, nil
}

// route mirrors selectUpstreamSnapshot using the projection's cached rules.
func (sc *webSubtitleScope) route(ctx context.Context, path string) (upstreamRequestSnapshot, error) {
	runtime, err := sc.loadRuntime(ctx)
	if err != nil {
		return upstreamRequestSnapshot{}, err
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.rules == nil && sc.rulesErr == nil {
		rules, err := sc.server.store.ListRouteRules(ctx)
		if err != nil {
			sc.rulesErr = err
		} else if rules == nil {
			sc.rules = []RouteRule{}
		} else {
			sc.rules = rules
		}
	}
	if sc.rulesErr != nil {
		return upstreamRequestSnapshot{}, sc.rulesErr
	}
	return upstreamRequestSnapshotForRoute(runtime, sc.rules, http.MethodGet, path, routepolicy.TransportHTTP)
}
