package adminquery

import (
	"context"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbschema"
)

func newTestApp(t *testing.T) core.App {
	t.Helper()
	app, err := tests.NewTestAppWithConfig(core.BaseAppConfig{
		DataDir:       t.TempDir(),
		EncryptionEnv: "test",
	})
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	t.Cleanup(app.Cleanup)
	if err := pbschema.Ensure(app); err != nil {
		t.Fatalf("ensure schema: %v", err)
	}
	return app
}

func TestListUsersEmpty(t *testing.T) {
	app := newTestApp(t)
	q := New(app, 2)
	page, err := q.ListUsersPage(context.Background(), UserListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 0 || page.Total != 0 || page.UserCount != 0 || page.ActiveCount != 0 || page.HasMore {
		t.Fatalf("page=%+v", page)
	}
}

func TestGetUpstreamUnconfigured(t *testing.T) {
	app := newTestApp(t)
	q := New(app, 2)
	up, err := q.GetUpstream(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if up.Configured {
		t.Fatal("expected unconfigured")
	}
	if up.PasswordSet || up.TokenSet {
		t.Fatal("secrets flags must be false")
	}
}

func TestListAuditWindowValidation(t *testing.T) {
	app := newTestApp(t)
	q := New(app, 2)
	now := time.Now().UTC()
	_, err := q.ListAuditPage(context.Background(), AuditFilter{From: now.Add(-48 * time.Hour), To: now, Limit: 10})
	if err == nil {
		t.Fatal("expected window error")
	}
	page, err := q.ListAuditPage(context.Background(), AuditFilter{From: now.Add(-time.Hour), To: now, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.Items == nil {
		t.Fatal("want non-nil slice")
	}
}

func TestListPolicies(t *testing.T) {
	app := newTestApp(t)
	q := New(app, 2)
	policies, err := q.ListPolicies(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(policies) == 0 {
		t.Fatal("expected default policies from schema ensure")
	}
}

func TestListUsersAndSessionsUseBoundedLimits(t *testing.T) {
	if MaxListLimit <= 0 {
		t.Fatal("MaxListLimit must be positive")
	}
	if MaxListLimit > 500 {
		t.Fatalf("MaxListLimit=%d exceeds hard cap 500", MaxListLimit)
	}
	app := newTestApp(t)
	q := New(app, 2)
	if _, err := q.ListUsersPage(context.Background(), UserListFilter{Limit: MaxListLimit + 100}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.ListSessionsPage(context.Background(), SessionListFilter{}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.ListSessionsPage(context.Background(), SessionListFilter{UserID: "missing-user"}); err != nil {
		t.Fatal(err)
	}
}

func TestListAuditReleasesSemaphoreAfterQuery(t *testing.T) {
	app := newTestApp(t)
	q := New(app, 1)
	now := time.Now().UTC()
	from, to := now.Add(-time.Hour), now

	// Fill the single concurrency slot via a successful audit query, then ensure
	// a second call can still acquire (semaphore not leaked).
	if _, err := q.ListAuditPage(context.Background(), AuditFilter{From: from, To: to, Limit: 10}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.ListAuditPage(context.Background(), AuditFilter{From: from, To: to, Limit: 10}); err != nil {
		t.Fatalf("semaphore leak after ListAuditPage: %v", err)
	}

	// Validation failures must release immediately so later queries can proceed.
	if _, err := q.ListAuditPage(context.Background(), AuditFilter{From: now.Add(-48 * time.Hour), To: now, Limit: 10}); err == nil {
		t.Fatal("expected window error")
	}
	if _, err := q.ListAuditPage(context.Background(), AuditFilter{From: from, To: to, Limit: 10}); err != nil {
		t.Fatalf("semaphore leak after validation error: %v", err)
	}
}
