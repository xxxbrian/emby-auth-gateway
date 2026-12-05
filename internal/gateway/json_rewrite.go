package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

const redactedCredential = "[redacted]"

func isUserIDQueryKey(key string) bool {
	return strings.EqualFold(key, "UserId") || strings.EqualFold(key, "ControllingUserId")
}

func isServerIDQueryKey(key string) bool {
	return strings.EqualFold(key, "ServerId")
}

// rewriteUserPathSegment replaces an exact whole user-ID segment in /Users/{id}
// (or /Users/{id}/...) while preserving the route spelling, remaining segments,
// and any trailing slash.
func rewriteUserPathSegment(escapedPath, fromID, toID string) string {
	if fromID == "" || toID == "" {
		return escapedPath
	}
	trimmed, hadLeadingSlash := strings.CutPrefix(escapedPath, "/")
	route, rest, hasID := strings.Cut(trimmed, "/")
	name, err := url.PathUnescape(route)
	if err != nil || !hasID || !strings.EqualFold(name, "Users") {
		return escapedPath
	}
	escapedID, _, _ := strings.Cut(rest, "/")
	id, err := url.PathUnescape(escapedID)
	if err != nil || id != fromID {
		return escapedPath
	}
	prefix := ""
	if hadLeadingSlash {
		prefix = "/"
	}
	return prefix + route + "/" + url.PathEscape(toID) + rest[len(escapedID):]
}

func replaceLiteralToken(s, from, to string) (string, bool) {
	if from == "" || !strings.Contains(s, from) {
		return s, false
	}
	next := strings.ReplaceAll(s, from, to)
	return next, next != s
}

// proxyURL builds the upstream URL for an escaped gateway-relative path and
// raw query under the structured path-segment and query-key rewrite contract.
func (rw proxyRewriter) proxyURL(escapedRel, rawQuery string) (*url.URL, error) {
	q, err := parseRawQuery(rawQuery)
	if err != nil {
		return nil, errMalformedQuery
	}
	rw.rewriteRequestQuery(q, false)
	if rw.session != nil {
		escapedRel = rewriteUserPathSegment(escapedRel, rw.session.SyntheticUserID, rw.upstream.userID)
	}
	u, err := backendURL(rw.upstream.baseURL, escapedRel)
	if err != nil {
		return nil, err
	}
	u.RawQuery = q.Encode()
	return u, nil
}

// rewriteRequestQuery rewrites request query or form values in place: strict
// auth keys and gateway-token values map to the upstream token (including
// embedded tokens in keys and values when embedToken is true for form bodies),
// while user and server IDs match only exact values under their known keys.
func (rw proxyRewriter) rewriteRequestQuery(q url.Values, embedToken bool) bool {
	upstream, gatewayToken := rw.upstream, rw.clientToken
	syntheticID := ""
	if rw.session != nil {
		syntheticID = rw.session.SyntheticUserID
	}
	type keyRename struct {
		oldKey, newKey string
		vals           []string
	}
	changed := false
	var renames []keyRename
	for key, vals := range q {
		strictAuth := isStrictQueryAuthKey(key)
		userKey := isUserIDQueryKey(key)
		serverKey := isServerIDQueryKey(key)
		for i, val := range vals {
			next := val
			switch {
			case (strictAuth && strings.TrimSpace(val) != "") || (gatewayToken != "" && val == gatewayToken):
				next = upstream.token
			case embedToken && gatewayToken != "" && strings.Contains(val, gatewayToken):
				next = strings.ReplaceAll(val, gatewayToken, upstream.token)
			case userKey && syntheticID != "" && upstream.userID != "" && val == syntheticID:
				next = upstream.userID
			case serverKey && rw.serverID != "" && upstream.serverID != "" && val == rw.serverID:
				next = upstream.serverID
			}
			if next != val {
				vals[i] = next
				changed = true
			}
		}
		q[key] = vals
		if embedToken {
			if nextKey, ok := replaceLiteralToken(key, gatewayToken, upstream.token); ok {
				renames = append(renames, keyRename{oldKey: key, newKey: nextKey, vals: vals})
			}
		}
	}
	for _, r := range renames {
		delete(q, r.oldKey)
	}
	for _, r := range renames {
		q[r.newKey] = append(q[r.newKey], r.vals...)
		changed = true
	}
	return changed
}

// rewriteRequestBodyData applies the request-side structured rewrite contract.
// Clean payloads skip decoding and allocation; JSON and form bodies substitute
// literal gateway tokens across strings and keys while matching user and server
// IDs only at exact field/key boundaries; plain text never rewrites IDs.
func (rw proxyRewriter) rewriteRequestBodyData(contentType string, route proxyRoute, data []byte) io.Reader {
	if len(data) == 0 || rw.session == nil {
		return bytes.NewReader(data)
	}
	mediaType, _, _ := mime.ParseMediaType(contentType)
	switch {
	case isJSONMediaType(mediaType) || (contentType == "" && looksLikeJSON(data)):
		if !requestBytesNeedScan(data, rw.clientToken, rw.session.SyntheticUserID, rw.serverID, true) {
			return bytes.NewReader(data)
		}
		var value any
		if err := decodeEmbyJSON(data, &value); err == nil {
			rewritten, changed := rw.rewriteRequestJSONValue(value, route.isUserObject())
			if !changed {
				return bytes.NewReader(data)
			}
			if encoded, err := json.Marshal(rewritten); err == nil {
				return bytes.NewReader(encoded)
			}
		}
	case mediaType == "application/x-www-form-urlencoded":
		if !formBytesNeedScan(data, rw.clientToken, rw.session.SyntheticUserID, rw.serverID) {
			return bytes.NewReader(data)
		}
		if q, err := url.ParseQuery(string(data)); err == nil {
			if !rw.rewriteRequestQuery(q, true) {
				return bytes.NewReader(data)
			}
			return strings.NewReader(q.Encode())
		}
	}
	if rw.clientToken != "" {
		tokenBytes := []byte(rw.clientToken)
		if bytes.Contains(data, tokenBytes) {
			return bytes.NewReader(bytes.ReplaceAll(data, tokenBytes, []byte(rw.upstream.token)))
		}
	}
	return bytes.NewReader(data)
}

func requestBytesNeedScan(data []byte, token, userID, serverID string, checkEscape bool) bool {
	if checkEscape && bytes.IndexByte(data, '\\') >= 0 {
		return true
	}
	return (token != "" && bytes.Contains(data, []byte(token))) ||
		(userID != "" && bytes.Contains(data, []byte(userID))) ||
		(serverID != "" && bytes.Contains(data, []byte(serverID)))
}

func formBytesNeedScan(data []byte, token, userID, serverID string) bool {
	if bytes.ContainsAny(data, "%+") || requestBytesNeedScan(data, token, userID, serverID, false) {
		return true
	}
	for _, key := range strictQueryAuthKeys {
		if bytes.Contains(data, []byte(key)) {
			return true
		}
	}
	return false
}

type jsonFieldKind uint8

const (
	jsonFieldOther jsonFieldKind = iota
	jsonFieldMediaURL
	jsonFieldToken
	jsonFieldServerID
	jsonFieldUserID
	jsonFieldID
	jsonFieldUserObject
	jsonFieldGatewayAddress
	jsonFieldGatewayAddresses
)

var foldedJSONFields = map[string]jsonFieldKind{
	"directstreamurl":   jsonFieldMediaURL,
	"transcodingurl":    jsonFieldMediaURL,
	"deliveryurl":       jsonFieldMediaURL,
	"accesstoken":       jsonFieldToken,
	"token":             jsonFieldToken,
	"serverid":          jsonFieldServerID,
	"userid":            jsonFieldUserID,
	"controllinguserid": jsonFieldUserID,
	"id":                jsonFieldID,
	"user":              jsonFieldUserObject,
	"localaddress":      jsonFieldGatewayAddress,
	"wanaddress":        jsonFieldGatewayAddress,
	"remoteaddresses":   jsonFieldGatewayAddresses,
	"localaddresses":    jsonFieldGatewayAddresses,
}

func classifyJSONField(key string) jsonFieldKind {
	switch key {
	case "DirectStreamUrl", "TranscodingUrl", "DeliveryUrl":
		return jsonFieldMediaURL
	case "AccessToken", "Token":
		return jsonFieldToken
	case "ServerId":
		return jsonFieldServerID
	case "UserId", "ControllingUserId":
		return jsonFieldUserID
	case "Id":
		return jsonFieldID
	case "User":
		return jsonFieldUserObject
	case "LocalAddress", "WanAddress":
		return jsonFieldGatewayAddress
	case "RemoteAddresses", "LocalAddresses":
		return jsonFieldGatewayAddresses
	}
	if len(key) < 2 || len(key) > 17 {
		return jsonFieldOther
	}
	var lower [17]byte
	for i := range len(key) {
		c := key[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		lower[i] = c
	}
	return foldedJSONFields[string(lower[:len(key)])]
}

func (rw proxyRewriter) rewriteRequestJSONValue(v any, inUserObject bool) (any, bool) {
	upstream, gatewayToken := rw.upstream, rw.clientToken
	syntheticID := ""
	if rw.session != nil {
		syntheticID = rw.session.SyntheticUserID
	}
	switch x := v.(type) {
	case map[string]any:
		type keyRename struct {
			oldKey, newKey string
			val            any
		}
		changed := false
		var renames []keyRename
		for k, val := range x {
			kind := classifyJSONField(k)
			nextVal := val
			if s, ok := val.(string); ok {
				if next, replaced := replaceLiteralToken(s, gatewayToken, upstream.token); replaced {
					x[k], nextVal, changed = next, next, true
				} else if (kind == jsonFieldUserID || (kind == jsonFieldID && inUserObject)) &&
					syntheticID != "" && upstream.userID != "" && s == syntheticID && s != upstream.userID {
					x[k], nextVal, changed = upstream.userID, upstream.userID, true
				} else if kind == jsonFieldServerID && rw.serverID != "" && upstream.serverID != "" && s == rw.serverID && s != upstream.serverID {
					x[k], nextVal, changed = upstream.serverID, upstream.serverID, true
				}
			} else {
				switch val.(type) {
				case map[string]any, []any:
					if next, itemChanged := rw.rewriteRequestJSONValue(val, kind == jsonFieldUserObject); itemChanged {
						x[k], nextVal, changed = next, next, true
					}
				}
			}
			if nextKey, ok := replaceLiteralToken(k, gatewayToken, upstream.token); ok {
				renames = append(renames, keyRename{oldKey: k, newKey: nextKey, val: nextVal})
			}
		}
		for _, r := range renames {
			delete(x, r.oldKey)
		}
		for _, r := range renames {
			x[r.newKey] = r.val
			changed = true
		}
		return x, changed
	case []any:
		changed := false
		for i, item := range x {
			if s, ok := item.(string); ok {
				if next, ok := replaceLiteralToken(s, gatewayToken, upstream.token); ok {
					x[i] = next
					changed = true
				}
				continue
			}
			switch item.(type) {
			case map[string]any, []any:
				if next, itemChanged := rw.rewriteRequestJSONValue(item, false); itemChanged {
					x[i] = next
					changed = true
				}
			}
		}
		return x, changed
	case string:
		return replaceLiteralToken(x, gatewayToken, upstream.token)
	default:
		return v, false
	}
}

func (rw proxyRewriter) rewriteResponseJSONString(kind jsonFieldKind, s string) string {
	session, upstream := rw.session, rw.upstream
	switch {
	case kind == jsonFieldMediaURL:
		return rw.rewriteMediaReference(s, false)
	case kind == jsonFieldToken && upstream.token != "" && s == upstream.token:
		return rw.clientToken
	case kind == jsonFieldServerID && ((upstream.serverID != "" && s == upstream.serverID) || (s == "" && rw.serverID != "")):
		return rw.serverID
	case (kind == jsonFieldUserID || kind == jsonFieldID) && upstream.userID != "" && s == upstream.userID:
		return session.SyntheticUserID
	case kind == jsonFieldID && upstream.serverID != "" && s == upstream.serverID:
		return rw.serverID
	default:
		return rw.scrubJSONString(s)
	}
}

// rewriteJSONValue rewrites a request-owned decoded JSON tree in place.
// Known identity fields match exact values, media URL fields route through the
// specialized URL rewriter, and all other string leaves only scrub credentials.
func (rw proxyRewriter) rewriteJSONValue(v any) any {
	session, publicGatewayBase := rw.session, rw.publicBase
	if session == nil && publicGatewayBase == "" {
		return v
	}
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			kind := classifyJSONField(k)
			if publicGatewayBase != "" {
				if kind == jsonFieldGatewayAddress {
					x[k] = publicGatewayBase
					continue
				}
				if kind == jsonFieldGatewayAddresses {
					x[k] = []string{publicGatewayBase}
					continue
				}
			}
			if s, ok := val.(string); ok {
				if session != nil {
					if next := rw.rewriteResponseJSONString(kind, s); next != s {
						x[k] = next
					}
				}
				continue
			}
			switch val.(type) {
			case map[string]any, []any:
				x[k] = rw.rewriteJSONValue(val)
			}
		}
		return x
	case []any:
		for i, item := range x {
			switch val := item.(type) {
			case string:
				if session != nil {
					if next := rw.scrubJSONString(val); next != val {
						x[i] = next
					}
				}
			case map[string]any, []any:
				x[i] = rw.rewriteJSONValue(val)
			}
		}
		return x
	case string:
		if session == nil {
			return x
		}
		return rw.scrubJSONString(x)
	default:
		return v
	}
}

func scrubTokenString(s, token string) (string, bool) {
	if token == "" {
		return s, true
	}
	out := s
	if strings.Contains(out, token) {
		out = strings.ReplaceAll(out, token, redactedCredential)
	}
	if textContainsCredential(out, token) {
		return "", false
	}
	return out, true
}

func (rw proxyRewriter) scrubJSONString(s string) string {
	out, ok := scrubTokenString(s, rw.upstream.token)
	if !ok {
		return redactedCredential
	}
	return out
}

func (rw proxyRewriter) scrubHeaderValue(value string) (string, bool) {
	return scrubTokenString(value, rw.upstream.token)
}

func (rw proxyRewriter) scrubCredentialBytes(data []byte) ([]byte, error) {
	token := rw.upstream.token
	if token == "" {
		return data, nil
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, errUnsafeProxyText
	}
	out := data
	tokenBytes := []byte(token)
	if bytes.Contains(out, tokenBytes) {
		out = bytes.ReplaceAll(out, tokenBytes, []byte(redactedCredential))
	}
	if textContainsCredential(string(out), token) {
		return nil, errUnsafeProxyText
	}
	return out, nil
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
