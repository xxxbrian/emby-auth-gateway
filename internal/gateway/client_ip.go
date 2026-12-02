package gateway

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// TrustedProxy mirrors PocketBase's core.TrustedProxyConfig: the request
// headers that carry the client IP when the gateway sits behind a proxy, and
// whether the leftmost (instead of the rightmost) valid IP is used.
type TrustedProxy struct {
	Headers       []string
	UseLeftmostIP bool
}

// clientIP derives the client IP with the same algorithm as PocketBase's
// RequestEvent.RealIP, driven by the app's trusted-proxy settings, so the
// gateway and the admin surface agree on one switch. Forwarded headers are
// ignored unless the operator configured them as trusted; otherwise the
// connection's RemoteAddr is used.
func (s *Server) clientIP(r *http.Request) string {
	return clientIPFrom(r, s.trustedProxy())
}

func (s *Server) trustedProxy() TrustedProxy {
	if s != nil && s.cfg.TrustedProxy != nil {
		return s.cfg.TrustedProxy()
	}
	return TrustedProxy{}
}

func clientIPFrom(r *http.Request, trusted TrustedProxy) string {
	for _, h := range trusted.Headers {
		values := r.Header.Values(h)
		if len(values) == 0 {
			continue
		}
		// The last header value is the one controlled by the nearest proxy.
		list := values[len(values)-1]
		if list == "" {
			continue
		}
		ips := strings.Split(list, ",")
		if trusted.UseLeftmostIP {
			for _, ip := range ips {
				if parsed, err := netip.ParseAddr(strings.TrimSpace(ip)); err == nil {
					return parsed.StringExpanded()
				}
			}
		} else {
			for i := len(ips) - 1; i >= 0; i-- {
				if parsed, err := netip.ParseAddr(strings.TrimSpace(ips[i])); err == nil {
					return parsed.StringExpanded()
				}
			}
		}
	}
	return remoteAddrIP(r)
}

// remoteAddrIP matches PocketBase's RemoteIP for well-formed addresses and
// keeps the raw value otherwise, so audit rows never lose the peer address.
func remoteAddrIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if parsed, err := netip.ParseAddr(host); err == nil {
		return parsed.StringExpanded()
	}
	return host
}
