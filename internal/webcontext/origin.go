package webcontext

import (
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// RequestOrigin returns the scheme and validated authority visible to the client.
func RequestOrigin(r *http.Request, trustForwarded bool) url.URL {
	if r == nil {
		return url.URL{}
	}
	origin := url.URL{Scheme: "http"}
	if r.TLS != nil {
		origin.Scheme = "https"
	}
	if trustForwarded {
		if scheme := strings.ToLower(nearestForwarded(r.Header.Values("X-Forwarded-Proto"))); scheme == "http" || scheme == "https" {
			origin.Scheme = scheme
		}
		origin.Host = originAuthority(nearestForwarded(r.Header.Values("X-Forwarded-Host")), origin.Scheme)
	}
	if origin.Host == "" {
		origin.Host = originAuthority(r.Host, origin.Scheme)
	}
	return origin
}

func nearestForwarded(values []string) string {
	if len(values) == 0 {
		return ""
	}
	last := values[len(values)-1]
	return strings.TrimSpace(last[strings.LastIndexByte(last, ',')+1:])
}

func originAuthority(authority, scheme string) string {
	parsed, err := url.Parse(scheme + "://" + authority)
	if err != nil || parsed.Host != authority || parsed.Hostname() == "" || strings.HasSuffix(authority, ":") {
		return ""
	}
	host := strings.ToLower(parsed.Hostname())
	if strings.HasPrefix(authority, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return ""
		}
		host = "[" + ip.String() + "]"
	} else if strings.ContainsFunc(host, func(char rune) bool {
		return !(char >= 'a' && char <= 'z' || char >= '0' && char <= '9' || char == '-' || char == '.' || char == '_')
	}) {
		return ""
	}
	port := parsed.Port()
	if port == "" {
		return host
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return ""
	}
	if scheme == "http" && number == 80 || scheme == "https" && number == 443 {
		return host
	}
	return host + ":" + strconv.FormatUint(number, 10)
}
