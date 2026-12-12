package adminapi

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/security"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminauth"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminquery"
)

// seedDirectoryUser creates an enabled gateway user for directory listings.
// The password is a placeholder hash: the directory never authenticates, so
// hundreds of bcrypt rounds would only slow the tests down.
func seedDirectoryUser(t *testing.T, app core.App, username, synthetic string) string {
	t.Helper()
	col, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatal(err)
	}
	r := core.NewRecord(col)
	r.Set("username", username)
	r.Set("synthetic_user_id", synthetic)
	r.SetEmail(security.RandomString(12) + "@directory.test")
	r.SetRaw(core.FieldNamePassword, &core.PasswordFieldValue{Hash: security.RandomString(60)})
	r.Set("enabled", true)
	if err := app.Save(r); err != nil {
		t.Fatalf("seed user %q: %v", username, err)
	}
	return r.Id
}

// seedDirectorySession creates one gateway session; a zero revoked means the
// session was never revoked.
func seedDirectorySession(t *testing.T, app core.App, userID, username string, expires, revoked time.Time) string {
	t.Helper()
	col, err := app.FindCollectionByNameOrId("gateway_sessions")
	if err != nil {
		t.Fatal(err)
	}
	r := core.NewRecord(col)
	r.Set("gateway_token_hash", security.RandomString(64))
	r.Set("gateway_user", userID)
	r.Set("gateway_username", username)
	r.Set("synthetic_user_id", "synthetic-"+username)
	r.Set("expires_at", expires.UTC())
	if !revoked.IsZero() {
		r.Set("revoked_at", revoked.UTC())
	}
	if err := app.Save(r); err != nil {
		t.Fatalf("seed session for %q: %v", username, err)
	}
	return r.Id
}

func TestUsersDirectoryHTTPBeyondListCap(t *testing.T) {
	app := newTestApp(t)
	h := buildHandler(t, app, adminauth.NewStore(20))
	cookie := recordSession(t, app, h)
	const users = adminquery.MaxListLimit + 1
	for i := 0; i < users; i++ {
		seedDirectoryUser(t, app, fmt.Sprintf("user-%03d", i), fmt.Sprintf("synthetic-%03d", i))
	}

	// The default page reports the truncation instead of hiding 501 users.
	body := decodeObject(t, phase2Get(t, h, cookie, "/admin/api/v1/users"))
	requireKeys(t, "users page", body, "items", "has_more", "next_cursor", "total", "active_count", "user_count")
	first, _ := body["items"].([]any)
	if len(first) != adminquery.MaxListLimit || body["has_more"] != true {
		t.Fatalf("items=%d has_more=%v", len(first), body["has_more"])
	}
	if body["total"] != float64(users) || body["user_count"] != float64(users) {
		t.Fatalf("total=%v user_count=%v", body["total"], body["user_count"])
	}
	next, _ := body["next_cursor"].(string)
	if next == "" {
		t.Fatal("missing next_cursor on a truncated page")
	}
	last, _ := first[len(first)-1].(map[string]any)["username"].(string)

	second := decodeObject(t, phase2Get(t, h, cookie, "/admin/api/v1/users?cursor="+url.QueryEscape(next)))
	rest, _ := second["items"].([]any)
	if len(rest) != users-adminquery.MaxListLimit || second["has_more"] != false || second["next_cursor"] != "" {
		t.Fatalf("second page: items=%d has_more=%v cursor=%v", len(rest), second["has_more"], second["next_cursor"])
	}
	if name, _ := rest[0].(map[string]any)["username"].(string); name <= last {
		t.Fatalf("second page started at %q after %q", name, last)
	}
	if second["total"] != float64(users) {
		t.Fatalf("total changed with the cursor: %v", second["total"])
	}

	// A search narrows the page and total, never the directory size.
	searched := decodeObject(t, phase2Get(t, h, cookie, "/admin/api/v1/users?q=USER-00&limit=2"))
	if searched["total"] != float64(10) || searched["user_count"] != float64(users) {
		t.Fatalf("search totals: total=%v user_count=%v", searched["total"], searched["user_count"])
	}
	if items, _ := searched["items"].([]any); len(items) != 2 || searched["has_more"] != true {
		t.Fatalf("search page: items=%v has_more=%v", searched["items"], searched["has_more"])
	}

	// Oversized limits are capped, never served in full.
	capped := decodeObject(t, phase2Get(t, h, cookie, "/admin/api/v1/users?limit=1000"))
	if items, _ := capped["items"].([]any); len(items) != adminquery.MaxListLimit || capped["has_more"] != true {
		t.Fatalf("capped page: items=%d has_more=%v", len(items), capped["has_more"])
	}
}

func TestUsersDirectoryHTTPContract(t *testing.T) {
	app := newTestApp(t)
	h := buildHandler(t, app, adminauth.NewStore(20))
	cookie := recordSession(t, app, h)
	now := time.Now().UTC()
	alice := seedDirectoryUser(t, app, "alice", "s-alice")
	seedDirectoryUser(t, app, "bob", "s-bob")
	seedDirectorySession(t, app, alice, "alice", now.Add(time.Hour), time.Time{})
	seedDirectorySession(t, app, alice, "alice", now.Add(-time.Hour), time.Time{})
	seedDirectorySession(t, app, alice, "alice", now.Add(time.Hour), now.Add(-time.Minute))

	rr := phase2Get(t, h, cookie, "/admin/api/v1/users")
	body := decodeObject(t, rr)
	items, _ := body["items"].([]any)
	if len(items) != 2 || body["total"] != float64(2) || body["user_count"] != float64(2) || body["active_count"] != float64(1) {
		t.Fatalf("users page: %v", body)
	}
	row, _ := items[0].(map[string]any)
	if row["username"] != "alice" || row["active_sessions"] != float64(1) {
		t.Fatalf("alice row: %v", row)
	}
	if _, ok := row["synthetic_user_id"]; !ok {
		t.Fatalf("row lost its identity fields: %v", row)
	}

	// The detail view keeps its old shape (and does not need list counts).
	detail := decodeObject(t, phase2Get(t, h, cookie, "/admin/api/v1/users/"+alice))
	if detail["username"] != "alice" || detail["enabled"] != true {
		t.Fatalf("detail: %v", detail)
	}
	if _, ok := detail["active_sessions"]; ok {
		t.Fatalf("detail grew a list-only field: %v", detail)
	}

	q := url.Values{"q": {"BOB"}}
	if got := decodeObject(t, phase2Get(t, h, cookie, "/admin/api/v1/users?"+q.Encode())); got["total"] != float64(1) {
		t.Fatalf("search: %v", got)
	}
	for _, test := range []struct {
		query  string
		status int
		code   string
	}{
		{"limit=0", http.StatusBadRequest, "invalid_request"},
		{"limit=abc", http.StatusBadRequest, "invalid_request"},
		{"cursor=not-a-cursor", http.StatusBadRequest, "invalid_query"},
		{"q=BOB%00ignored", http.StatusBadRequest, "invalid_query"},
		{"q=%FF", http.StatusBadRequest, "invalid_query"},
		{"q=" + strings.Repeat("a", adminquery.MaxSearchLength+1), http.StatusBadRequest, "invalid_query"},
	} {
		decodeEnvelope(t, phase2Get(t, h, cookie, "/admin/api/v1/users?"+test.query), test.status, test.code)
	}
}

func TestSessionsDirectoryHTTPContract(t *testing.T) {
	app := newTestApp(t)
	h := buildHandler(t, app, adminauth.NewStore(20))
	cookie := recordSession(t, app, h)
	now := time.Now().UTC()
	alice := seedDirectoryUser(t, app, "alice", "s-alice")
	bob := seedDirectoryUser(t, app, "bob", "s-bob")
	seedDirectorySession(t, app, alice, "alice", now.Add(time.Hour), time.Time{})
	seedDirectorySession(t, app, alice, "alice", now.Add(2*time.Hour), time.Time{})
	seedDirectorySession(t, app, alice, "alice", now.Add(-time.Hour), time.Time{})
	seedDirectorySession(t, app, alice, "alice", now.Add(time.Hour), now.Add(-time.Minute))
	seedDirectorySession(t, app, bob, "bob", now.Add(time.Hour), time.Time{})

	body := decodeObject(t, phase2Get(t, h, cookie, "/admin/api/v1/sessions"))
	requireKeys(t, "sessions page", body, "items", "has_more", "next_cursor", "total", "active_count")
	if body["total"] != float64(5) || body["active_count"] != float64(3) || body["has_more"] != false {
		t.Fatalf("sessions page: %v", body)
	}
	items, _ := body["items"].([]any)
	if len(items) != 5 {
		t.Fatalf("items=%d", len(items))
	}

	for _, test := range []struct {
		query  string
		total  int
		active int
	}{
		{"user_id=" + alice, 4, 2},
		{"active=true", 3, 3},
		{"active=false", 2, 3},
		{"user_id=" + alice + "&active=true", 2, 2},
		{"user_id=" + alice + "&active=false", 2, 2},
		{"user_id=missing", 0, 0},
	} {
		page := decodeObject(t, phase2Get(t, h, cookie, "/admin/api/v1/sessions?"+test.query))
		if page["total"] != float64(test.total) || page["active_count"] != float64(test.active) {
			t.Fatalf("query %q: total=%v active_count=%v", test.query, page["total"], page["active_count"])
		}
		for _, raw := range page["items"].([]any) {
			row := raw.(map[string]any)
			if strings.HasSuffix(test.query, "active=true") && row["active"] != true {
				t.Fatalf("active filter returned an inactive session: %v", row)
			}
			if strings.HasSuffix(test.query, "active=false") && row["active"] != false {
				t.Fatalf("inactive filter returned an active session: %v", row)
			}
		}
	}

	// Paging never repeats and never drops a session.
	seen := map[string]bool{}
	cursor := ""
	for {
		page := decodeObject(t, phase2Get(t, h, cookie, "/admin/api/v1/sessions?user_id="+alice+"&limit=1&cursor="+url.QueryEscape(cursor)))
		for _, raw := range page["items"].([]any) {
			id := raw.(map[string]any)["id"].(string)
			if seen[id] {
				t.Fatalf("repeated session %s", id)
			}
			seen[id] = true
		}
		if page["has_more"] != true {
			if page["next_cursor"] != "" {
				t.Fatalf("final page kept a cursor: %v", page["next_cursor"])
			}
			break
		}
		cursor = page["next_cursor"].(string)
	}
	if len(seen) != 4 {
		t.Fatalf("paged %d sessions", len(seen))
	}

	for _, test := range []struct {
		query  string
		status int
		code   string
	}{
		{"active=maybe", http.StatusBadRequest, "invalid_request"},
		{"limit=x", http.StatusBadRequest, "invalid_request"},
		{"cursor=not-a-cursor", http.StatusBadRequest, "invalid_query"},
		{"user_id=" + strings.Repeat("a", 81), http.StatusBadRequest, "invalid_query"},
	} {
		decodeEnvelope(t, phase2Get(t, h, cookie, "/admin/api/v1/sessions?"+test.query), test.status, test.code)
	}

	// A cursor is bound to its user scope, so it cannot leak another user's
	// page boundaries.
	first := decodeObject(t, phase2Get(t, h, cookie, "/admin/api/v1/sessions?limit=1"))
	foreign, _ := first["next_cursor"].(string)
	decodeEnvelope(t, phase2Get(t, h, cookie, "/admin/api/v1/sessions?user_id="+alice+"&cursor="+url.QueryEscape(foreign)), http.StatusBadRequest, "invalid_query")
}
