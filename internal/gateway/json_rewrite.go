package gateway

import (
	"bytes"
	"mime"
	"net/http"
	"strings"
)

func (rw proxyRewriter) rewriteJSONValue(v any) any {
	session, upstream, gatewayToken, publicGatewayBase, gatewayServerID := rw.session, rw.upstream, rw.clientToken, rw.publicBase, rw.serverID
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, v := range x {
			if raw, ok := v.(string); ok && session != nil && (strings.EqualFold(k, "DirectStreamUrl") || strings.EqualFold(k, "TranscodingUrl")) {
				out[k] = rw.rewriteMediaReference(raw, false)
			} else {
				out[k] = rw.rewriteJSONValue(v)
			}
			if s, ok := out[k].(string); ok && session != nil {
				switch strings.ToLower(k) {
				case "accesstoken":
					if upstream.token != "" && s == upstream.token {
						out[k] = gatewayToken
					}
				case "serverid":
					if s == upstream.serverID || s == "" {
						out[k] = gatewayServerID
					}
				case "userid":
					if upstream.userID != "" && s == upstream.userID {
						out[k] = session.SyntheticUserID
					}
				case "id":
					if upstream.userID != "" && s == upstream.userID {
						out[k] = session.SyntheticUserID
					} else if s == upstream.serverID {
						out[k] = gatewayServerID
					}
				}
			}
		}
		if publicGatewayBase != "" {
			if _, ok := out["LocalAddress"]; ok {
				out["LocalAddress"] = publicGatewayBase
			}
			if _, ok := out["WanAddress"]; ok {
				out["WanAddress"] = publicGatewayBase
			}
			if _, ok := out["RemoteAddresses"]; ok {
				out["RemoteAddresses"] = []string{publicGatewayBase}
			}
			if _, ok := out["LocalAddresses"]; ok {
				out["LocalAddresses"] = []string{publicGatewayBase}
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = rw.rewriteJSONValue(item)
		}
		return out
	case string:
		if session == nil {
			return x
		}
		return rw.rewriteString(x)
	default:
		return v
	}
}

func (rw proxyRewriter) rewriteBytes(data []byte) []byte {
	if rw.session == nil {
		return data
	}
	return []byte(rw.rewriteString(string(data)))
}

func (rw proxyRewriter) rewriteM3U8(data []byte, rel string) []byte {
	if rw.session == nil {
		return data
	}
	return rewriteM3U8MediaReferences(data, rel, rw.session, rw.upstream, rw.clientToken, rw.publicBase, rw.serverID)
}

func (rw proxyRewriter) rewriteMediaReference(value string, absolute bool) string {
	return rewriteMediaReference(value, rw.session, rw.upstream, rw.clientToken, rw.publicBase, rw.serverID, absolute)
}

func (rw proxyRewriter) rewriteResponseLocation(value, requestRel string) string {
	return rewriteResponseLocation(value, requestRel, rw.session, rw.upstream, rw.clientToken, rw.publicBase, rw.serverID)
}

func (rw proxyRewriter) rewriteString(s string) string {
	if rw.upstream.token != "" {
		s = strings.ReplaceAll(s, rw.upstream.token, rw.clientToken)
	}
	if rw.upstream.userID != "" {
		s = strings.ReplaceAll(s, rw.upstream.userID, rw.session.SyntheticUserID)
	}
	if rw.upstream.serverID != "" {
		s = strings.ReplaceAll(s, rw.upstream.serverID, rw.serverID)
	}
	return s
}

func copyRequestHeaders(dst, src http.Header) {
	nominated := connectionNominatedHeaders(src)
	for k, vals := range src {
		if _, hop := nominated[http.CanonicalHeaderKey(k)]; hop || isHopHeader(k) || strings.EqualFold(k, "Content-Length") || strings.EqualFold(k, "Accept-Encoding") {
			continue
		}
		for _, val := range vals {
			dst.Add(k, val)
		}
	}
	stripResourceCookie(dst)
}

func isHopHeader(k string) bool {
	switch strings.ToLower(k) {
	case "connection", "proxy-connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade":
		return true
	default:
		return false
	}
}

func isJSONContentType(ct string) bool {
	mt, _, _ := mime.ParseMediaType(ct)
	return isJSONMediaType(mt)
}

func isJSONMediaType(mt string) bool {
	return mt == "application/json" || strings.HasSuffix(mt, "+json")
}

func looksLikeJSON(data []byte) bool {
	data = bytes.TrimSpace(data)
	return len(data) > 0 && (data[0] == '{' || data[0] == '[')
}

func isImageContentType(ct string) bool {
	mt, _, _ := mime.ParseMediaType(ct)
	return strings.HasPrefix(mt, "image/")
}

func headerHasToken(h http.Header, name, token string) bool {
	for _, value := range h.Values(name) {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func isRewriteableContentType(ct string) bool {
	if ct == "" {
		return true
	}
	mt, _, _ := mime.ParseMediaType(ct)
	return mt == "application/json" || strings.HasSuffix(mt, "+json") || strings.HasPrefix(mt, "text/") || mt == "application/x-www-form-urlencoded"
}
