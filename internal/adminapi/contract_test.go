package adminapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/adminauth"
)

// adminCall sends an authenticated same-origin request with the CSRF token.
func adminCall(t *testing.T, h http.Handler, csrf string, cookie *http.Cookie, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := withSameOrigin(httptest.NewRequest(method, path, bytes.NewReader(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(adminauth.CSRFHeader, csrf)
	req.AddCookie(cookie)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

// nextMilli waits past the current millisecond: optimistic-concurrency
// tokens compare stored timestamps at millisecond precision.
func nextMilli() { time.Sleep(2 * time.Millisecond) }

func decodeObject(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rr.Code, rr.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("body %q: %v", rr.Body.String(), err)
	}
	return out
}

func requireKeys(t *testing.T, what string, got map[string]any, keys ...string) {
	t.Helper()
	if len(got) != len(keys) {
		t.Fatalf("%s keys=%v want %v", what, got, keys)
	}
	for _, k := range keys {
		if _, ok := got[k]; !ok {
			t.Fatalf("%s missing %q: %v", what, k, got)
		}
	}
}

func TestPathPolicyAPISpeaksSnakeCaseAndPutRequiresEnabled(t *testing.T) {
	h, csrf, cookie := setupEndpointAdmin(t)
	created := decodeObject(t, adminCall(t, h, csrf, cookie, http.MethodPost, "/admin/api/v1/path-policies", map[string]any{"method": "GET", "path": "/Contract/Probe", "action": "deny", "reason": "contract", "priority": 5}))
	requireKeys(t, "policy", created, "id", "method", "path", "action", "reason", "priority", "enabled", "updated")
	if created["enabled"] != true {
		t.Fatalf("create without enabled must default to enabled: %v", created)
	}
	list := decodeObject(t, adminCall(t, h, csrf, cookie, http.MethodGet, "/admin/api/v1/path-policies", nil))
	items, _ := list["items"].([]any)
	if len(items) == 0 {
		t.Fatal("no policies listed")
	}
	requireKeys(t, "listed policy", items[0].(map[string]any), "id", "method", "path", "action", "reason", "priority", "enabled", "updated")

	decision := decodeObject(t, adminCall(t, h, csrf, cookie, http.MethodGet, "/admin/api/v1/path-policies/preview?method=GET&path=/Contract/Probe", nil))
	requireKeys(t, "decision", decision, "allowed", "action", "policy_id", "reason")
	if decision["allowed"] != false || decision["policy_id"] != created["id"] || decision["reason"] != "contract" {
		t.Fatalf("decision=%v", decision)
	}

	path := "/admin/api/v1/path-policies/" + created["id"].(string)
	replace := map[string]any{"method": "GET", "path": "/Contract/Probe", "action": "allow", "reason": "contract", "priority": 5, "updated": created["updated"]}
	decodeEnvelope(t, adminCall(t, h, csrf, cookie, http.MethodPut, path, replace), http.StatusBadRequest, "enabled_required")
	replace["enabled"] = false
	nextMilli()
	updated := decodeObject(t, adminCall(t, h, csrf, cookie, http.MethodPut, path, replace))
	if updated["enabled"] != false || updated["action"] != "allow" {
		t.Fatalf("updated=%v", updated)
	}
	// The token from before the update is now stale.
	decodeEnvelope(t, adminCall(t, h, csrf, cookie, http.MethodPut, path, replace), http.StatusConflict, "policy_conflict")
}

func TestEndpointPutRequiresEnabledAndHonoursUpdatedToken(t *testing.T) {
	h, csrf, cookie := setupEndpointAdmin(t)
	created := decodeObject(t, adminCall(t, h, csrf, cookie, http.MethodPost, "/admin/api/v1/upstream/endpoints", map[string]any{"key": "cf", "base_url": "https://cf.example"}))
	if created["enabled"] != true {
		t.Fatalf("create without enabled must default to enabled: %v", created)
	}
	path := "/admin/api/v1/upstream/endpoints/" + created["id"].(string)
	replace := map[string]any{"key": "cf", "base_url": "https://cf2.example", "is_default": false, "updated": created["updated"]}
	decodeEnvelope(t, adminCall(t, h, csrf, cookie, http.MethodPut, path, replace), http.StatusBadRequest, "enabled_required")
	replace["enabled"] = true
	nextMilli()
	updated := decodeObject(t, adminCall(t, h, csrf, cookie, http.MethodPut, path, replace))
	if updated["base_url"] != "https://cf2.example" {
		t.Fatalf("updated=%v", updated)
	}
	// A concurrent edit made the first token stale.
	decodeEnvelope(t, adminCall(t, h, csrf, cookie, http.MethodPut, path, replace), http.StatusConflict, "endpoint_conflict")
	replace["updated"] = "yesterday"
	decodeEnvelope(t, adminCall(t, h, csrf, cookie, http.MethodPut, path, replace), http.StatusBadRequest, "invalid_updated")
	// Without a token the PUT is an unconditional replace.
	delete(replace, "updated")
	replace["base_url"] = "https://cf3.example"
	if got := decodeObject(t, adminCall(t, h, csrf, cookie, http.MethodPut, path, replace)); got["base_url"] != "https://cf3.example" {
		t.Fatalf("untokened replace=%v", got)
	}
}

func TestRouteRulePutRequiresEnabled(t *testing.T) {
	h, csrf, cookie := setupEndpointAdmin(t)
	created := decodeObject(t, adminCall(t, h, csrf, cookie, http.MethodPost, "/admin/api/v1/route-rules", map[string]any{"path": "/Videos/{id}/stream", "target": "primary", "priority": 10}))
	if created["enabled"] != true {
		t.Fatalf("create without enabled must default to enabled: %v", created)
	}
	path := "/admin/api/v1/route-rules/" + created["id"].(string)
	replace := map[string]any{"path": "/Videos/{id}/stream", "target": "primary", "priority": 10, "updated": created["updated"]}
	decodeEnvelope(t, adminCall(t, h, csrf, cookie, http.MethodPut, path, replace), http.StatusBadRequest, "enabled_required")
	replace["enabled"] = false
	nextMilli()
	if got := decodeObject(t, adminCall(t, h, csrf, cookie, http.MethodPut, path, replace)); got["enabled"] != false {
		t.Fatalf("updated=%v", got)
	}
	decodeEnvelope(t, adminCall(t, h, csrf, cookie, http.MethodPut, path, replace), http.StatusConflict, "rule_conflict")
}
