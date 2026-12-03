package controlplane

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/pathpolicy"
	"github.com/xxxbrian/emby-auth-gateway/internal/routepolicy"
)

func TestPolicyAndRouteMutationsValidatePathPatterns(t *testing.T) {
	t.Parallel()
	app := seedEndpointTestApp(t)
	for _, test := range []struct {
		path  string
		valid bool
	}{
		{"Items/{id}", false},
		{"/Items/{1id}", false},
		{"/Items/{id}suffix", false},
		{"/Items/{id", false},
		{"/Items/*/Details", false},
		{"*", true},
		{"/*", true},
		{"/ItemsPrefix*", true},
		{"/Items/{section}/*", true},
		{" /Items/{item_Id2}/ ", true},
	} {
		t.Run(test.path, func(t *testing.T) {
			_, policyErr := UpsertPolicy(t.Context(), app, pathpolicy.Policy{Path: test.path, Action: "deny", Enabled: true})
			_, routeErr := UpsertRouteRule(t.Context(), app, routepolicy.Rule{Path: test.path, Target: "primary", Enabled: true})
			if (policyErr == nil) != test.valid || (routeErr == nil) != test.valid {
				t.Fatalf("policy error = %v, route error = %v, want valid = %t", policyErr, routeErr, test.valid)
			}
		})
	}
}

func TestUpsertPolicyPersistsLegacyWildcardMethod(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	created, err := UpsertPolicy(t.Context(), app, pathpolicy.Policy{
		Path: "/Items/Sample", Action: "deny", Enabled: true,
	})
	if err != nil {
		t.Fatalf("create policy with blank method: %v", err)
	}
	record, err := app.FindRecordById("path_policies", created.ID)
	if err != nil {
		t.Fatalf("reload policy: %v", err)
	}
	if got := record.GetString("method"); got != "*" {
		t.Fatalf("stored method = %q, want *", got)
	}
}

func TestUpsertPolicyOptimisticConcurrency(t *testing.T) {
	app := newTestApp(t)

	created, err := UpsertPolicy(context.Background(), app, pathpolicy.Policy{
		Method:   "GET",
		Path:     "/Items/TestConcurrency",
		Action:   "deny",
		Reason:   "test",
		Priority: 50,
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.ID == "" || created.Updated.IsZero() {
		t.Fatalf("created policy missing id/updated: %#v", created)
	}

	// Stale updated token must conflict.
	stale := created.Updated.Add(-time.Hour)
	_, err = UpsertPolicy(context.Background(), app, pathpolicy.Policy{
		ID:       created.ID,
		Method:   "GET",
		Path:     "/Items/TestConcurrency",
		Action:   "allow",
		Reason:   "stale",
		Priority: 50,
		Enabled:  true,
		Updated:  stale,
	})
	if !errors.Is(err, ErrPolicyConflict) {
		t.Fatalf("stale update err = %v, want ErrPolicyConflict", err)
	}

	// Matching updated token succeeds.
	updated, err := UpsertPolicy(context.Background(), app, pathpolicy.Policy{
		ID:       created.ID,
		Method:   "GET",
		Path:     "/Items/TestConcurrency",
		Action:   "allow",
		Reason:   "ok",
		Priority: 60,
		Enabled:  true,
		Updated:  created.Updated,
	})
	if err != nil {
		t.Fatalf("fresh update: %v", err)
	}
	if updated.Action != "allow" || updated.Priority != 60 {
		t.Fatalf("updated = %#v", updated)
	}

	// Omitting Updated still updates (optional concurrency).
	_, err = UpsertPolicy(context.Background(), app, pathpolicy.Policy{
		ID:       created.ID,
		Method:   "GET",
		Path:     "/Items/TestConcurrency",
		Action:   "deny",
		Reason:   "no token",
		Priority: 70,
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("update without token: %v", err)
	}
}
