package gateway

import "net/http"

// upgradeRetryTransport retries exactly one definitive backend 401 before the
// ReverseProxy takes ownership of a successful upgraded connection.
type upgradeRetryTransport struct {
	base http.RoundTripper
	ex   *proxyExchange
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
	ex := t.ex
	// Refresh must not inherit ReverseProxy's internal trace context. The retry
	// itself keeps req.Context so its cancellation/tracing remains intact.
	refreshed, ok, _ := ex.server.refreshAndAudit(ex.r.Context(), ex.upstream, upgradeUnauthorized, ex.refreshAudit("after upgrade unauthorized response", ""))
	if !ok {
		return resp, nil
	}
	ex.setUpstream(refreshed)
	_ = resp.Body.Close()
	retryURL, err := ex.proxyURL(refreshed)
	if err != nil {
		return nil, err
	}
	// req has already passed through ReverseProxy's Rewrite and hop-header
	// handling. Preserve that prepared shape, replacing only target and auth.
	retry := req.Clone(req.Context())
	retry.URL = retryURL
	retry.Host = retryURL.Host
	retry.RequestURI = ""
	ex.server.rewriteRequestHeaders(retry.Header, refreshed)
	return base.RoundTrip(retry)
}
