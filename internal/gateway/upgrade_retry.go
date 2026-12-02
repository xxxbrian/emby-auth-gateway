package gateway

import "net/http"

// upgradeRetryTransport retries exactly one definitive backend 401 before the
// ReverseProxy takes ownership of a successful upgraded connection.
type upgradeRetryTransport struct {
	base         http.RoundTripper
	server       *Server
	original     *http.Request
	session      *Session
	upstream     upstreamRequestSnapshot
	gatewayToken string
	rel          string
}

func (t *upgradeRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	// Refresh must not inherit ReverseProxy's internal trace context. The retry
	// itself keeps req.Context so its cancellation/tracing remains intact.
	refreshed, ok, _ := t.server.refreshAndAudit(t.original.Context(), t.upstream, &refreshAudit{r: t.original, rel: t.rel, session: t.session, when: "after upgrade unauthorized response"})
	if !ok {
		return resp, nil
	}
	t.upstream = refreshed
	_ = resp.Body.Close()
	retryURL, err := t.server.proxyURL(t.upstream, t.session, t.server.escapedRelativePath(t.original.URL), t.original.URL.RawQuery, t.gatewayToken)
	if err != nil {
		return nil, err
	}
	// req has already passed through ReverseProxy's Director and hop-header
	// handling. Preserve that prepared shape, replacing only target and auth.
	retry := req.Clone(req.Context())
	retry.URL = retryURL
	retry.Host = retryURL.Host
	retry.RequestURI = ""
	t.server.rewriteRequestHeaders(retry.Header, t.upstream)
	return base.RoundTrip(retry)
}
