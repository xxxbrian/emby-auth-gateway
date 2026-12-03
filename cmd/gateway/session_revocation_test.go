package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/controlplane"
	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbstore"
)

func TestGatewayUserEditsRevokeSessions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edit   func(context.Context, core.App, string) error
		revoke bool
	}{
		{
			name: "record password change",
			edit: func(_ context.Context, app core.App, userID string) error {
				return updateTestGatewayUser(app, userID, func(record *core.Record) {
					record.SetPassword("replacement-password")
				})
			},
			revoke: true,
		},
		{
			name: "record disable",
			edit: func(_ context.Context, app core.App, userID string) error {
				return updateTestGatewayUser(app, userID, func(record *core.Record) {
					record.Set("enabled", false)
				})
			},
			revoke: true,
		},
		{
			name: "unrelated record edit",
			edit: func(_ context.Context, app core.App, userID string) error {
				return updateTestGatewayUser(app, userID, func(record *core.Record) {
					record.SetEmail("updated@example.test")
				})
			},
		},
		{
			name: "control plane password reset",
			edit: func(ctx context.Context, app core.App, userID string) error {
				return controlplane.ResetUserPassword(ctx, app, userID, "replacement-password")
			},
			revoke: true,
		},
		{
			name: "control plane disable",
			edit: func(ctx context.Context, app core.App, userID string) error {
				return controlplane.SetUserEnabled(ctx, app, userID, false)
			},
			revoke: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newProductionGatewayApp(t)
			t.Cleanup(func() { _ = app.ClearBootstrap() })
			userID := createTestUser(t, app)
			otherID := createTestUserWithName(t, app, "other-viewer", "other-user")
			now := time.Now().UTC().Truncate(time.Millisecond)
			expires := now.Add(time.Hour)
			priorRevocation := now.Add(-time.Hour)
			createGatewaySession(t, app, userID, "viewer-session", expires, nil)
			createGatewaySession(t, app, userID, "revoked-session", expires, &priorRevocation)
			createGatewaySession(t, app, otherID, "other-session", expires, nil)

			if err := tc.edit(t.Context(), app, userID); err != nil {
				t.Fatalf("edit gateway user: %v", err)
			}
			assertGatewaySessionRevoked(t, app, "viewer-session", tc.revoke)
			assertGatewaySessionRevoked(t, app, "other-session", false)
			record, err := app.FindFirstRecordByData("gateway_sessions", "gateway_token_hash", "revoked-session")
			if err != nil {
				t.Fatal(err)
			}
			if got := record.GetDateTime("revoked_at").Time(); !got.Equal(priorRevocation) {
				t.Fatalf("prior revocation = %v, want %v", got, priorRevocation)
			}
		})
	}
}

func TestGatewayCLIUserPasswordChangeRevokesSessions(t *testing.T) {
	app := newProductionGatewayApp(t)
	t.Cleanup(func() { _ = app.ClearBootstrap() })
	userID := createTestUser(t, app)
	createGatewaySession(t, app, userID, "cli-session", time.Now().Add(time.Hour), nil)

	for _, step := range []struct {
		password string
		revoke   bool
	}{
		{password: "test-pass"},
		{password: "cli-replacement-password", revoke: true},
	} {
		if err := app.ClearBootstrap(); err != nil {
			t.Fatal(err)
		}
		assertGatewayCLIExitCode(t, 0, "--dir", app.DataDir(), "setup", "user", "--gateway-username", "alice", "--gateway-password", step.password)
		if err := app.Bootstrap(); err != nil {
			t.Fatal(err)
		}
		assertGatewaySessionRevoked(t, app, "cli-session", step.revoke)
	}
}

func TestGatewayUserEditRollbackPreservesSessions(t *testing.T) {
	app := newProductionGatewayApp(t)
	t.Cleanup(func() { _ = app.ClearBootstrap() })
	userID := createTestUser(t, app)
	createGatewaySession(t, app, userID, "rollback-session", time.Now().Add(time.Hour), nil)
	rollback := errors.New("roll back user edit")

	err := app.RunInTransaction(func(txApp core.App) error {
		if err := updateTestGatewayUser(txApp, userID, func(record *core.Record) {
			record.SetPassword("rolled-back-password")
		}); err != nil {
			return err
		}
		record, err := txApp.FindFirstRecordByData("gateway_sessions", "gateway_token_hash", "rollback-session")
		if err != nil {
			return err
		}
		if record.GetDateTime("revoked_at").IsZero() {
			t.Error("revocation is missing inside the user edit transaction")
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("transaction error = %v, want %v", err, rollback)
	}

	record, err := app.FindRecordById("users", userID)
	if err != nil {
		t.Fatal(err)
	}
	if !record.ValidatePassword("test-pass") {
		t.Fatal("rolled-back edit changed the persisted password")
	}
	assertGatewaySessionRevoked(t, app, "rollback-session", false)
}

func TestGatewayUserEditRollsBackWhenRevocationFails(t *testing.T) {
	app := newProductionGatewayApp(t)
	t.Cleanup(func() { _ = app.ClearBootstrap() })
	userID := createTestUser(t, app)
	createGatewaySession(t, app, userID, "rollback-session", time.Now().Add(time.Hour), nil)
	failure := errors.New("session update failed")
	app.OnRecordUpdateExecute("gateway_sessions").BindFunc(func(*core.RecordEvent) error {
		return failure
	})

	err := updateTestGatewayUser(app, userID, func(record *core.Record) {
		record.Set("enabled", false)
	})
	if !errors.Is(err, failure) {
		t.Errorf("user save error = %v, want %v", err, failure)
	}
	record, err := app.FindRecordById("users", userID)
	if err != nil {
		t.Fatal(err)
	}
	if !record.GetBool("enabled") {
		t.Error("user was disabled despite the failed session update")
	}
	assertGatewaySessionRevoked(t, app, "rollback-session", false)
}

func TestGatewaySessionCreationRechecksAuthenticatedUser(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edit   func(context.Context, core.App, string) error
		status int
		rows   int
	}{
		{
			name: "disable",
			edit: func(ctx context.Context, app core.App, userID string) error {
				return controlplane.SetUserEnabled(ctx, app, userID, false)
			},
			status: http.StatusUnauthorized,
		},
		{
			name: "stale record save after disable and re-enable",
			edit: func(ctx context.Context, app core.App, userID string) error {
				stale, err := app.FindRecordById("users", userID)
				if err != nil {
					return err
				}
				if err := controlplane.SetUserEnabled(ctx, app, userID, false); err != nil {
					return err
				}
				if err := controlplane.SetUserEnabled(ctx, app, userID, true); err != nil {
					return err
				}
				stale.Set("name", "Updated name")
				return app.Save(stale)
			},
			status: http.StatusUnauthorized,
		},
		{
			name: "password change",
			edit: func(ctx context.Context, app core.App, userID string) error {
				return controlplane.ResetUserPassword(ctx, app, userID, "replacement-password")
			},
			status: http.StatusUnauthorized,
		},
		{
			name: "unrelated edit",
			edit: func(_ context.Context, app core.App, userID string) error {
				return updateTestGatewayUser(app, userID, func(record *core.Record) {
					record.Set("name", "Updated name")
				})
			},
			status: http.StatusOK,
			rows:   1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newProductionGatewayApp(t)
			t.Cleanup(func() { _ = app.ClearBootstrap() })
			userID := createTestUser(t, app)
			store := &pausedGatewayAuthentication{
				Store:         pbstore.New(app),
				authenticated: make(chan error, 1),
				resume:        make(chan struct{}),
			}
			server := gateway.NewServer(gateway.Config{}, store)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/emby/Users/AuthenticateByName",
				strings.NewReader(`{"Username":"alice","Pw":"test-pass"}`))
			response := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				server.ServeHTTP(response, req)
			}()

			select {
			case err := <-store.authenticated:
				if err != nil {
					close(store.resume)
					<-done
					t.Fatalf("authenticate before user edit: %v", err)
				}
			case <-done:
				t.Fatalf("login completed before authentication checkpoint, status = %d", response.Code)
			}
			editErr := tc.edit(t.Context(), app, userID)
			close(store.resume)
			<-done
			if editErr != nil {
				t.Fatalf("edit user during login: %v", editErr)
			}

			if response.Code != tc.status {
				t.Errorf("login status = %d, want %d", response.Code, tc.status)
			}
			if tc.status == http.StatusUnauthorized && len(response.Result().Cookies()) != 0 {
				t.Error("denied login set a cookie")
			}
			records, err := app.FindAllRecords("gateway_sessions")
			if err != nil {
				t.Fatal(err)
			}
			if len(records) != tc.rows {
				t.Fatalf("session rows = %d, want %d", len(records), tc.rows)
			}
		})
	}
}

type pausedGatewayAuthentication struct {
	*pbstore.Store
	authenticated chan error
	resume        chan struct{}
}

func (s *pausedGatewayAuthentication) AuthenticateGatewayUser(ctx context.Context, username, password string) (*gateway.GatewayUser, error) {
	user, err := s.Store.AuthenticateGatewayUser(ctx, username, password)
	s.authenticated <- err
	<-s.resume
	return user, err
}

func updateTestGatewayUser(app core.App, userID string, edit func(*core.Record)) error {
	record, err := app.FindRecordById("users", userID)
	if err != nil {
		return err
	}
	edit(record)
	return app.Save(record)
}

func assertGatewaySessionRevoked(t *testing.T, app core.App, tokenHash string, want bool) {
	t.Helper()
	record, err := app.FindFirstRecordByData("gateway_sessions", "gateway_token_hash", tokenHash)
	if err != nil {
		t.Fatalf("find session %q: %v", tokenHash, err)
	}
	if got := !record.GetDateTime("revoked_at").IsZero(); got != want {
		t.Errorf("session %q revoked = %v, want %v", tokenHash, got, want)
	}
}
