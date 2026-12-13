package adminquery

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
)

func TestAdminReadsHonorDeadlineWhileReadPoolBusy(t *testing.T) {
	app := newTestApp(t)
	userID := seedDirectoryUser(t, app, "deadline-user", "deadline-synthetic")
	db := app.ConcurrentDB().(*dbx.DB).DB()
	db.SetMaxOpenConns(1)
	q := New(app, 1)
	reads := []struct {
		name string
		call func(context.Context) error
	}{
		{"GetUser", func(ctx context.Context) error {
			_, err := q.GetUser(ctx, userID)
			return err
		}},
		{"GetUserByUsername", func(ctx context.Context) error {
			_, err := q.GetUserByUsername(ctx, "deadline-user")
			return err
		}},
		{"ListPolicies", func(ctx context.Context) error {
			_, err := q.ListPolicies(ctx)
			return err
		}},
		{"PreviewPolicy", func(ctx context.Context) error {
			_, err := q.PreviewPolicy(ctx, "GET", "/Items")
			return err
		}},
		{"GetUpstream", func(ctx context.Context) error {
			_, err := q.GetUpstream(ctx)
			return err
		}},
		{"ListEndpoints", func(ctx context.Context) error {
			_, err := q.ListEndpoints(ctx)
			return err
		}},
		{"ListRouteRules", func(ctx context.Context) error {
			_, err := q.ListRouteRules(ctx)
			return err
		}},
		{"ListUserMedia", func(ctx context.Context) error {
			_, err := q.ListUserMedia(ctx, userID, "recent", "", 10)
			return err
		}},
	}
	for _, read := range reads {
		t.Run(read.name, func(t *testing.T) {
			// Pin the only connection. The guard frees it if a read ignores its deadline.
			conn, err := db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			guard := time.AfterFunc(time.Second, func() { _ = conn.Close() })
			defer guard.Stop()
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			if err := read.call(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("read with pinned connection: %v, want deadline exceeded", err)
			}
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			if err := read.call(t.Context()); err != nil {
				t.Fatalf("read after release: %v", err)
			}
		})
	}
}

func TestQueuedAdminReadHonorsDeadlineAndLeavesSlotFree(t *testing.T) {
	app := newTestApp(t)
	q := New(app, 1)
	readCtx, release, err := q.beginRead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if deadline, ok := readCtx.Deadline(); !ok || time.Until(deadline) > QueryTimeout {
		t.Fatal("read without a caller deadline must have a bounded lifetime")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := q.ListUsersPage(ctx, UserListFilter{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued read: %v, want deadline exceeded", err)
	}
	if got := len(q.sem); got != 1 {
		t.Fatalf("queued cancellation changed held slot count to %d", got)
	}
}
