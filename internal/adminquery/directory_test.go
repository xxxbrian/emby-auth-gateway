package adminquery

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/security"
	"github.com/pocketbase/pocketbase/tools/types"
)

// seedDirectoryUser creates an enabled gateway user. The directory only reads
// identity fields, so the password is a placeholder hash instead of 500+
// bcrypt rounds.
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

// seedDirectorySession creates one gateway session row. A zero revoked means
// the session was never revoked.
func seedDirectorySession(t *testing.T, app core.App, userID, username, synthetic string, expires, revoked time.Time) string {
	t.Helper()
	col, err := app.FindCollectionByNameOrId("gateway_sessions")
	if err != nil {
		t.Fatal(err)
	}
	r := core.NewRecord(col)
	r.Set("gateway_token_hash", security.RandomString(64))
	r.Set("gateway_user", userID)
	r.Set("gateway_username", username)
	r.Set("synthetic_user_id", synthetic)
	r.Set("expires_at", expires.UTC())
	if !revoked.IsZero() {
		r.Set("revoked_at", revoked.UTC())
	}
	if err := app.Save(r); err != nil {
		t.Fatalf("seed session for %q: %v", username, err)
	}
	return r.Id
}

// setSessionsCreated pins the stored created timestamp: autodate fields always
// take the save time, but paging fixtures need shared or ordered timestamps.
func setSessionsCreated(t *testing.T, app core.App, ids []string, at time.Time) {
	t.Helper()
	placeholders := make([]string, len(ids))
	params := dbx.Params{"at": at.UTC().Format(types.DefaultDateLayout)}
	for i, id := range ids {
		key := fmt.Sprintf("id%d", i)
		placeholders[i] = "{:" + key + "}"
		params[key] = id
	}
	query := "UPDATE gateway_sessions SET created = {:at} WHERE id IN (" + strings.Join(placeholders, ", ") + ")"
	if _, err := app.DB().NewQuery(query).Bind(params).Execute(); err != nil {
		t.Fatal(err)
	}
}

func pageUsernames(page UserPage) []string {
	out := make([]string, 0, len(page.Items))
	for _, row := range page.Items {
		out = append(out, row.Username)
	}
	return out
}

func TestUsersPageBeyondListCapKeepsEveryRowAndTotal(t *testing.T) {
	app := newTestApp(t)
	q := New(app, 4)
	const users = MaxListLimit + 1
	for i := 0; i < users; i++ {
		seedDirectoryUser(t, app, fmt.Sprintf("user-%03d", i), fmt.Sprintf("synthetic-%03d", i))
	}

	// A bare call keeps the old default of one hard-capped page, but now says
	// how many more rows exist instead of silently dropping them.
	first, err := q.ListUsersPage(t.Context(), UserListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Items) != MaxListLimit || !first.HasMore || first.NextCursor == "" {
		t.Fatalf("default page: items=%d has_more=%v cursor=%q", len(first.Items), first.HasMore, first.NextCursor)
	}
	if first.Total != users || first.UserCount != users || first.ActiveCount != 0 {
		t.Fatalf("default page counts: total=%d user_count=%d active_count=%d", first.Total, first.UserCount, first.ActiveCount)
	}

	seen := map[string]bool{}
	cursor, last := "", ""
	for pages := 1; ; pages++ {
		page, err := q.ListUsersPage(t.Context(), UserListFilter{Limit: 137, Cursor: cursor})
		if err != nil {
			t.Fatalf("page %d after %q: %v", pages, cursor, err)
		}
		if page.Total != users || page.UserCount != users {
			t.Fatalf("page %d totals changed with the cursor: %+v", pages, page)
		}
		names := pageUsernames(page)
		if !slices.IsSorted(names) {
			t.Fatalf("page %d is not in username order: %v", pages, names)
		}
		for _, name := range names {
			if seen[name] {
				t.Fatalf("page %d repeated %q", pages, name)
			}
			if last != "" && name <= last {
				t.Fatalf("page %d ordered %q after %q", pages, name, last)
			}
			seen[name] = true
			last = name
		}
		if !page.HasMore {
			if page.NextCursor != "" {
				t.Fatalf("final page kept next_cursor %q", page.NextCursor)
			}
			break
		}
		if page.NextCursor == "" {
			t.Fatalf("page %d reports has_more without a cursor", pages)
		}
		cursor = page.NextCursor
	}
	if len(seen) != users {
		t.Fatalf("paged %d of %d users", len(seen), users)
	}
}

func TestUsersPageCountsActiveSessionsPerRowAndGlobally(t *testing.T) {
	app := newTestApp(t)
	q := New(app, 2)
	now := time.Now().UTC()
	alice := seedDirectoryUser(t, app, "alice", "s-alice")
	bob := seedDirectoryUser(t, app, "bob", "s-bob")
	seedDirectorySession(t, app, alice, "alice", "s-alice", now.Add(time.Hour), time.Time{})
	seedDirectorySession(t, app, alice, "alice", "s-alice", now.Add(time.Hour), time.Time{})
	seedDirectorySession(t, app, alice, "alice", "s-alice", now.Add(-time.Hour), time.Time{})
	seedDirectorySession(t, app, bob, "bob", "s-bob", now.Add(time.Hour), now.Add(-time.Minute))

	page, err := q.ListUsersPage(t.Context(), UserListFilter{Query: "ali"})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || page.UserCount != 2 || len(page.Items) != 1 {
		t.Fatalf("filtered page: %+v", page)
	}
	row := page.Items[0]
	if row.ID != alice || row.ActiveSessions != 2 {
		t.Fatalf("row active sessions: %+v", row)
	}
	// Global active count ignores the search and counts only usable sessions.
	if page.ActiveCount != 2 {
		t.Fatalf("active_count=%d want 2 (alice's two usable sessions)", page.ActiveCount)
	}

	unfiltered, err := q.ListUsersPage(t.Context(), UserListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range unfiltered.Items {
		want := 0
		if row.ID == alice {
			want = 2
		}
		if row.ActiveSessions != want {
			t.Fatalf("%s active_sessions=%d want %d", row.Username, row.ActiveSessions, want)
		}
	}
}

func TestSessionsPagePagingTiesFiltersAndRevocation(t *testing.T) {
	app := newTestApp(t)
	q := New(app, 4)
	now := time.Now().UTC()
	alice := seedDirectoryUser(t, app, "alice", "s-alice")
	bob := seedDirectoryUser(t, app, "bob", "s-bob")
	const sessions = MaxListLimit + 1

	// Three shared timestamps with more rows per group than one page holds, so
	// only the id tie-break can keep paging stable.
	groups := []struct {
		count int
		at    time.Time
	}{{200, now.Add(-time.Minute)}, {200, now.Add(-2 * time.Minute)}, {101, now.Add(-3 * time.Minute)}}
	revoked, expired := 0, 0
	for _, group := range groups {
		ids := make([]string, 0, group.count)
		for i := 0; i < group.count; i++ {
			expires := now.Add(time.Hour)
			revokedAt := time.Time{}
			switch {
			case i < 2:
				revokedAt = now.Add(-time.Minute)
				revoked++
			case i == 2:
				expires = now.Add(-time.Minute)
				expired++
			}
			ids = append(ids, seedDirectorySession(t, app, alice, "alice", "s-alice", expires, revokedAt))
		}
		setSessionsCreated(t, app, ids, group.at)
	}
	seedDirectorySession(t, app, bob, "bob", "s-bob", now.Add(time.Hour), time.Time{})

	inactive := revoked + expired
	active := sessions - inactive

	seen := map[string]bool{}
	cursor, lastCreated, lastID := "", "", ""
	for pages := 1; ; pages++ {
		page, err := q.ListSessionsPage(t.Context(), SessionListFilter{UserID: alice, Limit: 128, Cursor: cursor})
		if err != nil {
			t.Fatalf("page %d after %q: %v", pages, cursor, err)
		}
		if page.Total != sessions || page.ActiveCount != active {
			t.Fatalf("page %d totals changed with the cursor: %+v", pages, page)
		}
		if len(page.Items) > 128 {
			t.Fatalf("page %d exceeded the limit: %d", pages, len(page.Items))
		}
		for _, row := range page.Items {
			if row.GatewayUserID != alice {
				t.Fatalf("page %d leaked another user's session: %+v", pages, row)
			}
			if seen[row.ID] {
				t.Fatalf("page %d repeated %s", pages, row.ID)
			}
			seen[row.ID] = true
			created := row.Created.Format(types.DefaultDateLayout)
			if lastCreated != "" && (created > lastCreated || (created == lastCreated && row.ID >= lastID)) {
				t.Fatalf("page %d ordered (%s,%s) after (%s,%s)", pages, created, row.ID, lastCreated, lastID)
			}
			lastCreated, lastID = created, row.ID
			if row.Active != (row.RevokedAt == nil && row.ExpiresAt.After(now)) {
				t.Fatalf("active flag disagrees with row state: %+v", row)
			}
		}
		if !page.HasMore {
			if page.NextCursor != "" {
				t.Fatalf("final page kept next_cursor %q", page.NextCursor)
			}
			break
		}
		cursor = page.NextCursor
	}
	if len(seen) != sessions {
		t.Fatalf("paged %d of %d sessions", len(seen), sessions)
	}
	for _, scope := range []struct {
		active bool
		total  int
	}{{true, active}, {false, inactive}} {
		page, err := q.ListSessionsPage(t.Context(), SessionListFilter{UserID: alice, Active: &scope.active})
		if err != nil {
			t.Fatal(err)
		}
		// active_count counts the user scope, not the selected active side.
		if page.Total != scope.total || page.ActiveCount != active {
			t.Fatalf("active=%v totals: total=%d active_count=%d", scope.active, page.Total, page.ActiveCount)
		}
		for _, row := range page.Items {
			if row.Active != scope.active {
				t.Fatalf("active=%v returned %+v", scope.active, row)
			}
		}
	}

	all, err := q.ListSessionsPage(t.Context(), SessionListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if all.Total != sessions+1 || all.ActiveCount != active+1 {
		t.Fatalf("unfiltered page: total=%d active_count=%d", all.Total, all.ActiveCount)
	}
	if !all.HasMore || len(all.Items) != MaxListLimit {
		t.Fatalf("default page: items=%d has_more=%v", len(all.Items), all.HasMore)
	}
}

func TestUserSearchIsLiteralCaseInsensitiveAndCoversBothFields(t *testing.T) {
	app := newTestApp(t)
	q := New(app, 2)
	longName := strings.Repeat("雪", MaxSearchLength)
	for _, user := range []struct{ username, synthetic string }{
		{"Alice", "s-one"},
		{"beta", "s-ALICE-two"},
		{"100%", "s-percent"},
		{"1000", "s-thousand"},
		{"a_b", "s-underscore"},
		{"axb", "s-x"},
		{"Ab[?]*x", "s-symbols"},
		{"BÉA", "Елена"},
		{longName, "s-long"},
		{`back\slash`, "s-backslash"},
	} {
		seedDirectoryUser(t, app, user.username, user.synthetic)
	}
	for _, test := range []struct {
		query string
		want  []string
	}{
		{"ALICE", []string{"Alice", "beta"}},
		{"  alice  ", []string{"Alice", "beta"}},
		{"100%", []string{"100%"}},
		{"a_b", []string{"a_b"}},
		{`\`, []string{`back\slash`}},
		{"percent", []string{"100%"}},
		{"[?]*", []string{"Ab[?]*x"}},
		{"béa", []string{"BÉA"}},
		{"елена", []string{"BÉA"}},
		{longName, []string{longName}},
		{"nothing-matches", nil},
	} {
		page, err := q.ListUsersPage(t.Context(), UserListFilter{Query: test.query})
		if err != nil {
			t.Fatalf("query %q: %v", test.query, err)
		}
		if got := pageUsernames(page); !slices.Equal(got, test.want) {
			t.Fatalf("query %q matched %v, want %v", test.query, got, test.want)
		}
		if page.Total != len(test.want) {
			t.Fatalf("query %q total=%d want %d", test.query, page.Total, len(test.want))
		}
	}
	if _, err := q.ListUsersPage(t.Context(), UserListFilter{Query: strings.Repeat("a", MaxSearchLength+1)}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("oversized search accepted: %v", err)
	}
}

func TestDirectoryCursorFitsEscapedSearchAndUsername(t *testing.T) {
	app := newTestApp(t)
	q := New(app, 1)
	// Both scope and username expand when the cursor is JSON encoded.
	prefix := strings.Repeat("&", MaxSearchLength-1)
	seedDirectoryUser(t, app, prefix+"a", "first")
	seedDirectoryUser(t, app, prefix+"b", "second")
	filter := UserListFilter{Query: prefix, Limit: 1}
	first, err := q.ListUsersPage(t.Context(), filter)
	if err != nil || !first.HasMore || first.NextCursor == "" {
		t.Fatalf("first page: %+v %v", first, err)
	}
	filter.Cursor = first.NextCursor
	second, err := q.ListUsersPage(t.Context(), filter)
	if err != nil || second.HasMore || len(second.Items) != 1 || second.Items[0].Username != prefix+"b" {
		t.Fatalf("second page: %+v %v", second, err)
	}
}

func TestDirectoryCursorsAreScopedAndValidated(t *testing.T) {
	app := newTestApp(t)
	q := New(app, 2)
	now := time.Now().UTC()
	var alice string
	for i := 0; i < 4; i++ {
		username := fmt.Sprintf("user-%d", i)
		id := seedDirectoryUser(t, app, username, "synthetic-"+username)
		if i == 0 {
			alice = id
		}
	}
	seedDirectorySession(t, app, alice, "user-0", "synthetic-user-0", now.Add(time.Hour), time.Time{})
	seedDirectorySession(t, app, alice, "user-0", "synthetic-user-0", now.Add(2*time.Hour), time.Time{})

	first, err := q.ListUsersPage(t.Context(), UserListFilter{Limit: 2})
	if err != nil || !first.HasMore || first.NextCursor == "" {
		t.Fatalf("first page: %+v %v", first, err)
	}
	for _, raw := range []string{"not-base64!", "e30", strings.Repeat("a", 8193)} {
		if _, err := q.ListUsersPage(t.Context(), UserListFilter{Cursor: raw}); !errors.Is(err, ErrInvalidQuery) {
			t.Fatalf("cursor %q accepted: %v", raw, err)
		}
	}
	// A cursor belongs to one search, user scope and kind of listing.
	if _, err := q.ListUsersPage(t.Context(), UserListFilter{Limit: 2, Query: "user-1", Cursor: first.NextCursor}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("cross-search cursor accepted: %v", err)
	}
	sessions, err := q.ListSessionsPage(t.Context(), SessionListFilter{Limit: 1})
	if err != nil || sessions.NextCursor == "" {
		t.Fatalf("sessions page: %+v %v", sessions, err)
	}
	if _, err := q.ListSessionsPage(t.Context(), SessionListFilter{Limit: 1, UserID: alice, Cursor: sessions.NextCursor}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("cross-scope sessions cursor accepted: %v", err)
	}
	if _, err := q.ListUsersPage(t.Context(), UserListFilter{Cursor: sessions.NextCursor}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("sessions cursor accepted by users: %v", err)
	}

	// A real cursor continues the same directory without changing any total.
	second, err := q.ListUsersPage(t.Context(), UserListFilter{Limit: 2, Cursor: first.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	if second.Total != 4 || second.UserCount != 4 || second.ActiveCount != 2 || second.HasMore {
		t.Fatalf("second page: %+v", second)
	}
	if got := pageUsernames(second); !slices.Equal(got, []string{"user-2", "user-3"}) {
		t.Fatalf("second page items: %v", got)
	}
}

func TestSessionsPageActiveBoundaryMatchesRowFlags(t *testing.T) {
	app := newTestApp(t)
	q := New(app, 1)
	now := time.Date(2026, time.July, 17, 12, 0, 0, 0, time.UTC)
	q.now = func() time.Time { return now }
	alice := seedDirectoryUser(t, app, "alice", "s-alice")
	expired := seedDirectorySession(t, app, alice, "alice", "s-alice", now, time.Time{})
	live := seedDirectorySession(t, app, alice, "alice", "s-alice", now.Add(time.Millisecond), time.Time{})

	// A session expiring exactly now is already over, in the filter and in
	// the row flag alike; the stored timestamp only holds milliseconds.
	page, err := q.ListSessionsPage(t.Context(), SessionListFilter{UserID: alice})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 || page.ActiveCount != 1 {
		t.Fatalf("page=%+v", page)
	}
	seen := map[string]bool{}
	for _, row := range page.Items {
		seen[row.ID] = true
		want := row.ID == live
		if row.Active != want {
			t.Fatalf("session %s active=%v want %v", row.ID, row.Active, want)
		}
	}
	if !seen[live] || !seen[expired] {
		t.Fatalf("missing boundary sessions: %v", seen)
	}
	// The grouped per-user count and the global count share the boundary.
	users, err := q.ListUsersPage(t.Context(), UserListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if users.ActiveCount != 1 || len(users.Items) != 1 || users.Items[0].ActiveSessions != 1 {
		t.Fatalf("users page=%+v", users)
	}
}

func TestDirectoryReleasesSemaphoreAndHonorsCancellation(t *testing.T) {
	app := newTestApp(t)
	q := New(app, 1)
	seedDirectoryUser(t, app, "alice", "s-alice")

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := q.ListUsersPage(cancelled, UserListFilter{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context: %v", err)
	}
	expired, expire := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer expire()
	if _, err := q.ListSessionsPage(expired, SessionListFilter{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired context: %v", err)
	}
	if _, err := q.ListUsersPage(t.Context(), UserListFilter{}); err != nil {
		t.Fatalf("semaphore leak after cancelled reads: %v", err)
	}
}
