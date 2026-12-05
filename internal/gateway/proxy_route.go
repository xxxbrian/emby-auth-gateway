package gateway

import (
	"net/http"
	"strings"
)

type proxyRouteKind uint8

const (
	routeUpstreamProxy proxyRouteKind = iota
	routeAnonymousItemImage
	routeAuthenticate
	routePublicSystemInfo
	routePing
	routePublicUsers
	routeBrandingConfig
	routeBrandingCSS
	routeLogout
	routeCurrentUser
	routeWebSubtitle
	routeAudioStop
	routeAudioStream
	routePlaybackReport
	routePlaybackKeepalive
	routeSessionCapabilities
	routeDisplayPreferences
	routePlayedItem
	routeFavoriteItem
	routeItemRating
	routeItemUserData
	routeHideFromResume
	routeResumeItems
	routeNextUp
	routeLatestItems
	routeSessions
	routePersonalItems
	routeWebSocketUpgrade
	routePlaybackInfo
	routeDownload
)

type routeStage uint8

const (
	routeStageUpstream routeStage = iota
	routeStagePreProxy
	routeStagePreUser
	routeStagePersonal
)

// proxyRoute is the single parsed routing result for one gateway request.
type proxyRoute struct {
	kind           proxyRouteKind
	stage          routeStage
	handle         func(*Server, *proxyExchange) bool
	rel            string
	escapedRel     string
	segments       []string
	public         bool
	anonymousImage bool
	cookieRoute    resourceRouteKind
	userID         string
	itemID         string
	playbackEvent  string
}

func (rt proxyRoute) acceptsClientCredentials() bool { return !rt.public }
func (rt proxyRoute) deniesOtherUser() bool          { return len(rt.segments) >= 4 && rt.userID != "" }
func (rt proxyRoute) isSessionsPath() bool {
	return len(rt.segments) == 1 && strings.EqualFold(rt.segments[0], "Sessions")
}
func (rt proxyRoute) isRecommendationsPath() bool {
	return len(rt.segments) == 2 && strings.EqualFold(rt.segments[0], "Movies") && strings.EqualFold(rt.segments[1], "Recommendations")
}

func (rt proxyRoute) isClearlyNonItemEndpoint() bool {
	if len(rt.segments) == 0 {
		return true
	}
	if strings.EqualFold(rt.segments[0], "Users") {
		return len(rt.segments) <= 2
	}
	switch strings.ToLower(rt.segments[0]) {
	case "system", "sessions", "displaypreferences", "devices", "plugins", "scheduledtasks", "startup", "auth", "web", "swagger":
		return true
	}
	return false
}

func (rt proxyRoute) isSubtitleDetail(method string) bool {
	return rt.kind == routePlaybackInfo || (method == http.MethodGet &&
		((len(rt.segments) == 2 && strings.EqualFold(rt.segments[0], "Items")) ||
			(len(rt.segments) == 4 && strings.EqualFold(rt.segments[0], "Users") && strings.EqualFold(rt.segments[2], "Items"))))
}

func (rt proxyRoute) mediaItemID() string {
	if len(rt.segments) >= 2 && (strings.EqualFold(rt.segments[0], "Videos") || strings.EqualFold(rt.segments[0], "Items")) {
		return strings.TrimSpace(rt.segments[1])
	}
	return ""
}

func (rt proxyRoute) segment(i int) string {
	if i < len(rt.segments) {
		return rt.segments[i]
	}
	return ""
}

type routeEntry struct {
	kind    proxyRouteKind
	stage   routeStage
	methods string // empty matches any method; otherwise "|"-separated
	pattern string // "/"-separated: literal (case-insensitive), "=literal" (exact case), or "*"
	public  bool
	itemSeg int8 // >0 copies segments[itemSeg] into route.itemID
	event   string
	match   func(*http.Request, proxyRoute) bool
	handle  func(*Server, *proxyExchange) bool
}

func always(fn func(*Server, *proxyExchange)) func(*Server, *proxyExchange) bool {
	return func(s *Server, ex *proxyExchange) bool { fn(s, ex); return true }
}

func httpRoute(fn func(*Server, http.ResponseWriter, *http.Request)) func(*Server, *proxyExchange) bool {
	return func(s *Server, ex *proxyExchange) bool { fn(s, ex.w, ex.r); return true }
}

func handleNoContent(_ *Server, ex *proxyExchange) bool {
	ex.w.WriteHeader(http.StatusNoContent)
	return true
}

// gatewayRoutes is the canonical dispatch table in precedence order.
// Public and pre-proxy routes precede authenticated local and specialized
// upstream routes; unmatched requests default to routeUpstreamProxy.
var gatewayRoutes = []routeEntry{
	{kind: routeAnonymousItemImage, stage: routeStagePreProxy, methods: "GET|HEAD", match: isAnonymousItemImageRequest, handle: always((*Server).handleAnonymousItemImage)},
	{kind: routeAuthenticate, stage: routeStagePreProxy, methods: "POST", pattern: "Users/AuthenticateByName", public: true, handle: httpRoute((*Server).handleAuthenticate)},
	{kind: routePublicSystemInfo, stage: routeStagePreProxy, methods: "GET", pattern: "System/Info/Public", public: true, handle: httpRoute((*Server).handlePublicSystemInfo)},
	{kind: routePing, stage: routeStagePreProxy, methods: "GET|POST", pattern: "System/Ping", public: true, handle: httpRoute((*Server).handlePing)},
	{kind: routePublicUsers, stage: routeStagePreProxy, methods: "GET", pattern: "Users/Public", public: true, handle: httpRoute((*Server).handlePublicUsers)},
	{kind: routeBrandingConfig, stage: routeStagePreProxy, methods: "GET", pattern: "Branding/Configuration", public: true, handle: httpRoute((*Server).handleBrandingConfiguration)},
	{kind: routeBrandingCSS, stage: routeStagePreProxy, methods: "GET", pattern: "Branding/Css.css", public: true, handle: httpRoute((*Server).handleBrandingCSS)},
	{kind: routeLogout, stage: routeStagePreProxy, methods: "POST", pattern: "Sessions/Logout", handle: always((*Server).handleLogout)},
	{kind: routeCurrentUser, stage: routeStagePreProxy, methods: "GET", pattern: "Users/*", handle: always((*Server).handleCurrentUser)},

	{kind: routeWebSubtitle, stage: routeStagePreUser, pattern: "Videos/*/=gateway-subtitles/*/*", itemSeg: 1, handle: (*Server).handleWebSubtitleRoute},
	{kind: routeAudioStop, stage: routeStagePreUser, methods: "POST", pattern: "Videos/ActiveEncodings/Delete", handle: (*Server).handleAudioStop},
	{kind: routeAudioStop, stage: routeStagePreUser, methods: "DELETE", pattern: "Videos/ActiveEncodings", handle: (*Server).handleAudioStop},
	{kind: routeAudioStream, stage: routeStagePreUser, pattern: "Videos/*/=audio/*/*", itemSeg: 1, handle: (*Server).handleAudioStream},

	{kind: routePlaybackReport, stage: routeStagePreUser, methods: "POST", pattern: "Sessions/Playing", event: "playing", handle: always((*Server).handlePlaybackReport)},
	{kind: routePlaybackReport, stage: routeStagePreUser, methods: "POST", pattern: "Sessions/Playing/Progress", event: "progress", handle: always((*Server).handlePlaybackReport)},
	{kind: routePlaybackReport, stage: routeStagePreUser, methods: "POST", pattern: "Sessions/Playing/Stopped", event: "stopped", handle: always((*Server).handlePlaybackReport)},
	{kind: routePlaybackKeepalive, stage: routeStagePreUser, methods: "POST", pattern: "Sessions/Playing/Ping", handle: handleNoContent},
	{kind: routeSessionCapabilities, stage: routeStagePreUser, methods: "POST", pattern: "Sessions/Capabilities", handle: handleNoContent},
	{kind: routeSessionCapabilities, stage: routeStagePreUser, methods: "POST", pattern: "Sessions/Capabilities/Full", handle: handleNoContent},
	{kind: routeDisplayPreferences, stage: routeStagePreUser, methods: "GET|POST", pattern: "DisplayPreferences/*", handle: (*Server).handleDisplayPreferences},

	{kind: routePlayedItem, stage: routeStagePersonal, methods: "POST|DELETE", pattern: "Users/*/PlayedItems/*", itemSeg: 3, handle: (*Server).handlePersonalStateWrite},
	{kind: routeFavoriteItem, stage: routeStagePersonal, methods: "POST|DELETE", pattern: "Users/*/FavoriteItems/*", itemSeg: 3, handle: (*Server).handlePersonalStateWrite},
	{kind: routeItemRating, stage: routeStagePersonal, methods: "POST|DELETE", pattern: "Users/*/Items/*/Rating", itemSeg: 3, handle: (*Server).handlePersonalStateWrite},
	{kind: routeItemUserData, stage: routeStagePersonal, methods: "POST", pattern: "Users/*/Items/*/UserData", itemSeg: 3, handle: (*Server).handlePersonalStateWrite},
	{kind: routeHideFromResume, stage: routeStagePersonal, methods: "POST", pattern: "Users/*/Items/*/HideFromResume", itemSeg: 3, handle: (*Server).handlePersonalStateWrite},

	{kind: routeResumeItems, stage: routeStagePersonal, methods: "GET", pattern: "Users/*/Items/Resume", handle: always((*Server).writeResumeItems)},
	{kind: routeNextUp, stage: routeStagePersonal, methods: "GET", pattern: "Shows/NextUp", handle: always((*Server).writeNextUpItems)},
	{kind: routeLatestItems, stage: routeStagePersonal, methods: "GET", pattern: "Users/*/Items/Latest", handle: always((*Server).writeLatestItems)},
	{kind: routeSessions, stage: routeStagePersonal, methods: "GET", pattern: "Sessions", handle: always((*Server).writeFilteredSessions)},
	{kind: routePersonalItems, stage: routeStagePersonal, methods: "GET", pattern: "Users/*/Items", handle: (*Server).handlePersonalFilteredItems},
	{kind: routePersonalItems, stage: routeStagePersonal, methods: "GET", pattern: "Items", handle: (*Server).handlePersonalFilteredItems},
	{kind: routePersonalItems, stage: routeStagePersonal, methods: "GET", pattern: "Shows/*/Episodes", handle: (*Server).handlePersonalFilteredItems},
	{kind: routePersonalItems, stage: routeStagePersonal, methods: "GET", pattern: "Shows/*/Seasons", handle: (*Server).handlePersonalFilteredItems},

	{kind: routeWebSocketUpgrade, stage: routeStageUpstream, methods: "GET", pattern: "embywebsocket", match: hasWebSocketUpgradeHeaders},
	{kind: routeWebSocketUpgrade, stage: routeStageUpstream, methods: "GET", pattern: "socket", match: hasWebSocketUpgradeHeaders},
	{kind: routePlaybackInfo, stage: routeStageUpstream, methods: "GET|POST", pattern: "Items/*/PlaybackInfo", itemSeg: 1, match: hasNonBlankSegment1},
	{kind: routeDownload, stage: routeStageUpstream, methods: "GET|HEAD", pattern: "Items/*/Download", itemSeg: 1, match: hasNonBlankSegment1},
}

func (s *Server) resolveProxyRoute(r *http.Request) (proxyRoute, bool) {
	rel, ok := s.relativePath(r.URL.Path)
	if !ok {
		return proxyRoute{}, false
	}
	return resolveRoute(r, rel, s.escapedRelativePath(r.URL)), true
}

func resolveRoute(r *http.Request, rel, escapedRel string) proxyRoute {
	if escapedRel == "" {
		escapedRel = rel
	}
	var segments []string
	if trimmed := strings.Trim(rel, "/"); trimmed != "" {
		segments = strings.Split(trimmed, "/")
	}
	cookieRoute, anonymousImage := classifyResourceRoute(r, rel, segments)
	route := proxyRoute{kind: routeUpstreamProxy, rel: rel, escapedRel: escapedRel, segments: segments, anonymousImage: anonymousImage, cookieRoute: cookieRoute}
	if len(segments) >= 2 && strings.EqualFold(segments[0], "Users") {
		route.userID = segments[1]
	}
	method := ""
	if r != nil {
		method = r.Method
	}
	for _, entry := range gatewayRoutes {
		if !methodAllowed(method, entry.methods) || (entry.pattern != "" && !matchRoutePattern(segments, entry.pattern)) {
			continue
		}
		if entry.match != nil && !entry.match(r, route) {
			continue
		}
		route.kind, route.stage, route.handle, route.public, route.playbackEvent = entry.kind, entry.stage, entry.handle, entry.public, entry.event
		if entry.itemSeg > 0 {
			route.itemID = segments[entry.itemSeg]
		}
		break
	}
	return route
}

func classifyResourceRoute(r *http.Request, rel string, segments []string) (resourceRouteKind, bool) {
	if r == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) || !canonicalResourceRoute(r, rel) {
		return resourceRouteNone, false
	}
	if resourceImageParts(segments) {
		return resourceRouteImage, strings.EqualFold(segments[0], "Items")
	}
	if (len(segments) >= 3 && (strings.EqualFold(segments[0], "Videos") || strings.EqualFold(segments[0], "Audio")) && segments[1] != "") ||
		(len(segments) == 3 && strings.EqualFold(segments[0], "Items") && segments[1] != "" && strings.EqualFold(segments[2], "Download")) {
		return resourceRouteMedia, false
	}
	return resourceRouteNone, false
}

func methodAllowed(method, allowed string) bool {
	if allowed == "" {
		return true
	}
	for m := range strings.SplitSeq(allowed, "|") {
		if m == method {
			return true
		}
	}
	return false
}

func matchRoutePattern(segments []string, pattern string) bool {
	i := 0
	for pat := range strings.SplitSeq(pattern, "/") {
		if i >= len(segments) {
			return false
		}
		seg := segments[i]
		i++
		if (pat == "*" && seg == "") || (strings.HasPrefix(pat, "=") && seg != pat[1:]) || (pat != "*" && !strings.HasPrefix(pat, "=") && !strings.EqualFold(seg, pat)) {
			return false
		}
	}
	return i == len(segments)
}

func isAnonymousItemImageRequest(r *http.Request, rt proxyRoute) bool {
	return rt.anonymousImage && r != nil && !hasAuthControlOccurrence(r) && !hasReservedResourceCookie(r)
}

func hasWebSocketUpgradeHeaders(r *http.Request, _ proxyRoute) bool {
	return r != nil && strings.EqualFold(r.Header.Get("Upgrade"), "websocket") && headerHasToken(r.Header, "Connection", "upgrade")
}

func hasNonBlankSegment1(_ *http.Request, rt proxyRoute) bool {
	return len(rt.segments) > 1 && strings.TrimSpace(rt.segments[1]) != ""
}
