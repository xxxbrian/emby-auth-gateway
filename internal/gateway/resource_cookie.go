package gateway

import (
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/webcontext"
)

const resourceCookieName = "__Secure-EmbyGatewayResource"

func (s *Server) resourceCookiePath() string {
	base := "/" + strings.Trim(s.cfg.GatewayBasePath, "/")
	if base == "/" {
		return base
	}
	return strings.TrimRight(base, "/")
}

func (s *Server) setResourceCookie(w http.ResponseWriter, token string, expires time.Time) {
	remaining := time.Until(expires)
	maxAge := int(remaining.Seconds())
	if maxAge < 1 {
		maxAge = 1
	}
	http.SetCookie(w, &http.Cookie{Name: resourceCookieName, Value: token, Path: s.resourceCookiePath(), Expires: expires, MaxAge: maxAge, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func (s *Server) clearResourceCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: resourceCookieName, Value: "", Path: s.resourceCookiePath(), MaxAge: -1, Expires: time.Unix(1, 0), Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

type resourceRouteKind uint8

const (
	resourceRouteNone resourceRouteKind = iota
	resourceRouteImage
	resourceRouteMedia
)

type resourceCookieContextKey struct{}

func resourceRoute(r *http.Request, rel string) resourceRouteKind {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return resourceRouteNone
	}
	if isWebSocketUpgradeRoute(r, rel) {
		return resourceRouteNone
	}
	if !canonicalResourceRoute(r, rel) {
		return resourceRouteNone
	}
	parts := strings.Split(rel[1:], "/")
	if resourceImageParts(parts) {
		return resourceRouteImage
	}
	if len(parts) >= 3 && (strings.EqualFold(parts[0], "Videos") || strings.EqualFold(parts[0], "Audio")) && parts[1] != "" {
		for _, part := range parts[2:] {
			if part == "" {
				return resourceRouteNone
			}
		}
		return resourceRouteMedia
	}
	if len(parts) == 3 && strings.EqualFold(parts[0], "Items") && parts[1] != "" && strings.EqualFold(parts[2], "Download") {
		return resourceRouteMedia
	}
	return resourceRouteNone
}

func canonicalResourceRoute(r *http.Request, rel string) bool {
	if len(rel) < 2 || rel[0] != '/' || rel[1] == '/' || path.Clean(rel) != rel || strings.HasSuffix(rel, "/") || strings.Contains(rel, "\\") || hasURLControls(rel) {
		return false
	}
	escaped := strings.ToLower(r.URL.EscapedPath())
	return !strings.Contains(escaped, "%2f") && !strings.Contains(escaped, "%5c") && !strings.Contains(escaped, "%2e")
}

func resourceImageParts(parts []string) bool {
	if len(parts) != 4 && len(parts) != 5 {
		return false
	}
	if (!strings.EqualFold(parts[0], "Items") && !strings.EqualFold(parts[0], "Users")) || parts[1] == "" || !strings.EqualFold(parts[2], "Images") || parts[3] == "" {
		return false
	}
	if len(parts) == 5 {
		if parts[4] == "" {
			return false
		}
		for _, r := range parts[4] {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

func hasExplicitCredentialInput(r *http.Request) bool {
	for _, name := range []string{"X-Emby-Token", "X-MediaBrowser-Token", "X-Emby-Authorization", "Authorization"} {
		for _, value := range r.Header.Values(name) {
			if strings.TrimSpace(value) != "" {
				return true
			}
		}
	}
	q := r.URL.Query()
	for _, name := range append(append([]string{}, strictQueryAuthKeys...), genericQueryAuthKey) {
		for _, value := range q[name] {
			if strings.TrimSpace(value) != "" {
				return true
			}
		}
	}
	return false
}

// hasAuthControlOccurrence preserves authentication precedence for anonymous
// routes: an empty reserved control is still an explicit authentication attempt.
func hasAuthControlOccurrence(r *http.Request) bool {
	for key := range r.Header {
		for _, name := range []string{"X-Emby-Token", "X-MediaBrowser-Token", "X-Emby-Authorization", "Authorization"} {
			if strings.EqualFold(key, name) {
				return true
			}
		}
	}
	q, err := parseRawQuery(r.URL.RawQuery)
	if err != nil {
		return true
	}
	for _, name := range append(append([]string{}, strictQueryAuthKeys...), genericQueryAuthKey) {
		if _, ok := q[name]; ok {
			return true
		}
	}
	return false
}

func resourceCookieToken(r *http.Request, rel string) (string, resourceRouteKind, bool) {
	kind := resourceRoute(r, rel)
	if kind == resourceRouteNone || hasExplicitCredentialInput(r) {
		return "", resourceRouteNone, false
	}
	var token string
	for _, cookie := range r.Cookies() {
		if cookie.Name != resourceCookieName {
			continue
		}
		if token != "" || strings.TrimSpace(cookie.Value) == "" {
			return "", resourceRouteNone, false
		}
		token = cookie.Value
	}
	return token, kind, token != ""
}

func resourceRouteFromContext(r *http.Request) resourceRouteKind {
	kind, _ := r.Context().Value(resourceCookieContextKey{}).(resourceRouteKind)
	return kind
}

func isResourceRedirectPath(rel string) bool {
	if len(rel) < 2 || rel[0] != '/' || strings.Contains(rel, "\\") || hasURLControls(rel) {
		return false
	}
	parts := strings.Split(rel[1:], "/")
	if resourceImageParts(parts) {
		return true
	}
	if len(parts) >= 3 && (strings.EqualFold(parts[0], "Videos") || strings.EqualFold(parts[0], "Audio")) && parts[1] != "" {
		return true
	}
	return len(parts) == 3 && strings.EqualFold(parts[0], "Items") && parts[1] != "" && strings.EqualFold(parts[2], "Download")
}

func applyResourceCachePolicy(h http.Header, kind resourceRouteKind, status int) {
	if kind == resourceRouteNone {
		return
	}
	mergeVaryCookie(h)
	if kind == resourceRouteImage || (status != http.StatusOK && status != http.StatusPartialContent && status != http.StatusNotModified) {
		h.Set("Cache-Control", "private, no-store")
		return
	}
	if hasNoStoreDirective(h.Values("Cache-Control")) {
		h.Set("Cache-Control", "private, no-store")
		return
	}
	h.Set("Cache-Control", "private")
}

func hasNoStoreDirective(values []string) bool {
	for _, value := range values {
		for _, directive := range strings.Split(value, ",") {
			name, _, _ := strings.Cut(strings.TrimSpace(directive), "=")
			if strings.EqualFold(strings.TrimSpace(name), "no-store") {
				return true
			}
		}
	}
	return false
}

func mergeVaryCookie(h http.Header) {
	values := h.Values("Vary")
	for _, value := range values {
		if strings.TrimSpace(value) == "*" {
			return
		}
	}
	seen := map[string]bool{}
	parts := []string{}
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if part == "" || seen[strings.ToLower(part)] {
				continue
			}
			seen[strings.ToLower(part)] = true
			parts = append(parts, part)
		}
	}
	if !seen["cookie"] {
		parts = append(parts, "Cookie")
	}
	h.Del("Vary")
	h.Set("Vary", strings.Join(parts, ", "))
}

func resourceCookieMatches(r *http.Request, token string) bool {
	value, ok := resourceCookieTokenForLogout(r)
	return ok && value == token
}

func resourceCookieTokenForLogout(r *http.Request) (string, bool) {
	var token string
	for _, cookie := range r.Cookies() {
		if cookie.Name != resourceCookieName {
			continue
		}
		if token != "" || cookie.Value == "" {
			return "", false
		}
		token = cookie.Value
	}
	return token, token != ""
}

func stripResourceCookie(h http.Header) {
	values := h.Values("Cookie")
	if len(values) == 0 {
		return
	}
	var kept []string
	for _, value := range values {
		for _, part := range strings.Split(value, ";") {
			name, _, found := strings.Cut(strings.TrimSpace(part), "=")
			if found && (name == resourceCookieName || name == webcontext.CookieName) {
				continue
			}
			if strings.TrimSpace(part) != "" {
				kept = append(kept, strings.TrimSpace(part))
			}
		}
	}
	h.Del("Cookie")
	if len(kept) > 0 {
		h.Set("Cookie", strings.Join(kept, "; "))
	}
}
