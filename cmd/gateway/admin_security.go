package main

import (
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/adminauth"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
	"github.com/pocketbase/pocketbase/tools/router"
)

const (
	superuserCollectionName = core.CollectionNameSuperusers

	// 10 attempts / minute per IPv4 address or IPv6 subnet.
	superuserAuthRateLimit  = 10
	superuserAuthRateWindow = time.Minute

	superuserAuthRateMiddlewareId = "gatewaySuperuserAuthRateLimit"
	// Run with other early rate-limit middleware (before default PB rate limit).
	superuserAuthRateMiddlewarePriority = apis.DefaultRateLimitMiddlewarePriority - 1
)

// superuserAuthCollectionIDs returns identities used in PB auth paths:
// the collection name plus the resolved collection id when available.
func superuserAuthCollectionIDs(app core.App) []string {
	ids := []string{superuserCollectionName}
	if app == nil {
		return ids
	}
	col, err := app.FindCachedCollectionByNameOrId(superuserCollectionName)
	if err != nil || col == nil {
		return ids
	}
	if id := col.Id; id != "" && id != superuserCollectionName {
		ids = append(ids, id)
	}
	return ids
}

func isSuperuserAuthRateLimitedPath(path string, collectionIDs []string) bool {
	rest, ok := strings.CutPrefix(path, "/api/collections/")
	if !ok {
		return false
	}
	collection, action, ok := strings.Cut(rest, "/")
	if !ok || collection == "" || (!strings.EqualFold(collection, superuserCollectionName) && !slices.Contains(collectionIDs, collection)) {
		return false
	}
	switch action {
	case "auth-with-password", "auth-with-otp", "auth-with-oauth2", "auth-refresh",
		"request-otp", "request-password-reset", "confirm-password-reset",
		"request-verification", "confirm-verification", "request-email-change", "confirm-email-change":
		return true
	default:
		id, ok := strings.CutPrefix(action, "impersonate/")
		return ok && id != "" && !strings.Contains(id, "/")
	}
}

func bindSuperuserAuthRateLimit(r *router.Router[*core.RequestEvent], limiter *adminauth.RateLimiter, collectionIDs ...string) {
	if r == nil {
		return
	}
	if limiter == nil {
		limiter = adminauth.NewRateLimiter(superuserAuthRateLimit, superuserAuthRateWindow)
	}
	r.Bind(superuserAuthRateLimitMiddleware(limiter, collectionIDs))
}

func superuserAuthRateLimitMiddleware(limiter *adminauth.RateLimiter, collectionIDs []string) *hook.Handler[*core.RequestEvent] {
	// Copy so callers cannot mutate the matched set after bind.
	ids := append([]string(nil), collectionIDs...)
	return &hook.Handler[*core.RequestEvent]{
		Id:       superuserAuthRateMiddlewareId,
		Priority: superuserAuthRateMiddlewarePriority,
		Func: func(e *core.RequestEvent) error {
			if e.Request == nil || e.Request.Method != http.MethodPost {
				return e.Next()
			}
			if !isSuperuserAuthRateLimitedPath(e.Request.URL.Path, ids) {
				return e.Next()
			}
			if !limiter.Allow(adminauth.IPRateKey(e.RealIP())) {
				h := e.Response.Header()
				h.Set("Cache-Control", "no-store")
				return e.TooManyRequestsError("superuser auth rate limit exceeded", nil)
			}
			return e.Next()
		},
	}
}
