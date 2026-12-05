package gateway

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"time"
)

// upstreamAttemptError is a transport failure of one upstream attempt. It
// unwraps to the client error so cancellation and timeout checks still see it.
type upstreamAttemptError struct {
	err     error
	elapsed time.Duration
	// status is the status of a partial response returned with the error
	// (a failed redirect check), or 0. Its body is already closed.
	status int
}

func (e *upstreamAttemptError) Error() string { return e.err.Error() }
func (e *upstreamAttemptError) Unwrap() error { return e.err }

// newUpstreamRequest builds one upstream attempt against target. Forwarded
// client headers (inbound, may be nil) are copied first, then extra headers,
// then the upstream's auth headers, which always win.
func (s *Server) newUpstreamRequest(ctx context.Context, method string, target *url.URL, body io.Reader, inbound, extra http.Header, upstream upstreamRequestSnapshot) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, target.String(), body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.ContentLength = contentLength(body)
	}
	if inbound != nil {
		if method != http.MethodGet && method != http.MethodHead {
			inbound = withoutRangeHeaders(inbound)
		}
		copyRequestHeaders(req.Header, inbound)
	}
	for name, values := range extra {
		req.Header[name] = values
	}
	s.rewriteRequestHeaders(req.Header, upstream)
	req.Host = target.Host
	return req, nil
}

// doUpstream sends one upstream attempt with client (nil means the proxy
// client) and emits one upstream attempt observation. On success, the caller
// owns the close-once response body. On failure, doUpstream returns no
// response and an *upstreamAttemptError that preserves any rejected redirect's
// status. The HTTP client has already closed that redirect's body.
func (s *Server) doUpstream(client *http.Client, req *http.Request) (*http.Response, error) {
	if client == nil {
		client = s.proxyClient
	}
	started := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		s.emitUpstreamAttempt(started, 0, err)
		return nil, &upstreamAttemptError{err: err, elapsed: time.Since(started), status: status}
	}
	wrapResponseBodyOnce(resp)
	s.emitUpstreamAttempt(started, resp.StatusCode, nil)
	return resp, nil
}

// refreshAudit names the client exchange a backend token refresh serves, so
// the refresh outcome is audited against it. when completes the audit
// message, e.g. "after unauthorized response". path overrides ex.route.rel
// for derived internal fetches.
type refreshAudit struct {
	ex   *proxyExchange
	when string
	path string
}

// refreshAndAudit rotates the shared backend token once
// refreshAfterUnauthorized confirms global expiry, and audits the outcome
// when audit is non-nil. ok reports a confirmed, successful refresh; only
// then is the returned snapshot different from upstream.
func (s *Server) refreshAndAudit(ctx context.Context, upstream upstreamRequestSnapshot, audit *refreshAudit) (upstreamRequestSnapshot, bool, error) {
	webSocket := audit != nil && audit.ex != nil && audit.ex.isWebSocketUpgrade()
	refreshed, confirmed, err := s.refreshAfterUnauthorized(ctx, upstream, webSocket)
	if confirmed && err == nil {
		if audit != nil && audit.ex != nil {
			s.auditBackendTokenRefresh(audit.ex, audit.path, "backend_token_refresh", "backend token refreshed "+audit.when, http.StatusOK)
		}
		return refreshed, true, nil
	}
	if audit != nil && audit.ex != nil {
		s.auditBackendTokenRefreshFailure(ctx, audit.ex, audit.path, confirmed, err, "backend token refresh failed "+audit.when)
	}
	return upstream, false, err
}

// upstreamCall is an upstream request that is retried once with a refreshed
// backend token after a 401.
type upstreamCall struct {
	client *http.Client // nil means the proxy client
	// build makes the request for one attempt; retry is true for the attempt
	// after a token refresh, which must use the refreshed snapshot.
	build func(upstream upstreamRequestSnapshot, retry bool) (*http.Request, error)
	// noRetry, when set, runs on every 401 response; returning true hands the
	// response back as is. It may read the body if it restores it.
	noRetry func(resp *http.Response) bool
	audit   *refreshAudit // nil: refresh outcomes are not audited
}

// upstreamResult is the final attempt of an upstreamCall.
type upstreamResult struct {
	resp     *http.Response
	upstream upstreamRequestSnapshot // snapshot the final attempt used
	// refreshErr is the error of a refresh that did not lead to a retry.
	refreshErr error
}

// doUpstreamWithRefresh sends call and, on a 401 that refreshAfterUnauthorized
// confirms as global token expiry, closes that response and retries once with
// the refreshed snapshot. When the refresh is not confirmed or fails, the 401
// response is returned. Errors are build errors or *upstreamAttemptError.
func (s *Server) doUpstreamWithRefresh(ctx context.Context, upstream upstreamRequestSnapshot, call upstreamCall) (upstreamResult, error) {
	req, err := call.build(upstream, false)
	if err != nil {
		return upstreamResult{upstream: upstream}, err
	}
	resp, err := s.doUpstream(call.client, req)
	if err != nil {
		return upstreamResult{upstream: upstream}, err
	}
	result := upstreamResult{resp: resp, upstream: upstream}
	if resp.StatusCode != http.StatusUnauthorized || (call.noRetry != nil && call.noRetry(resp)) {
		return result, nil
	}
	refreshed, ok, refreshErr := s.refreshAndAudit(ctx, upstream, call.audit)
	if !ok {
		result.refreshErr = refreshErr
		return result, nil
	}
	_ = resp.Body.Close()
	result = upstreamResult{upstream: refreshed}
	req, err = call.build(refreshed, true)
	if err != nil {
		return result, err
	}
	resp, err = s.doUpstream(call.client, req)
	if err != nil {
		return result, err
	}
	result.resp = resp
	if resp.StatusCode == http.StatusUnauthorized && call.noRetry != nil {
		call.noRetry(resp)
	}
	return result, nil
}
