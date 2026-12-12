package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/controlplane"
	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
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

func TestGatewayUnrelatedRecordSavePreservesCredentials(t *testing.T) {
	const replacement = "replacement-password"
	for _, tc := range []struct {
		name     string
		prepare  func(*core.Record)
		edit     func(*core.Record)
		password string
		enabled  bool
	}{
		{
			name:     "stale password",
			edit:     func(record *core.Record) { record.SetPassword(replacement) },
			password: replacement,
			enabled:  true,
		},
		{
			name:     "stale enabled flag",
			edit:     func(record *core.Record) { record.Set("enabled", false) },
			password: "test-pass",
		},
		{
			name:     "stale email",
			edit:     func(record *core.Record) { record.SetEmail("changed@example.test") },
			password: "test-pass",
			enabled:  true,
		},
		{
			name:     "reused password",
			prepare:  func(record *core.Record) { record.SetPassword("interim-password") },
			edit:     func(record *core.Record) { record.SetPassword(replacement) },
			password: replacement,
			enabled:  true,
		},
		{
			name:     "reused enabled flag",
			prepare:  func(record *core.Record) { record.Set("enabled", false) },
			edit:     func(record *core.Record) { record.Set("enabled", true) },
			password: "test-pass",
			enabled:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newProductionGatewayApp(t)
			t.Cleanup(func() { _ = app.ClearBootstrap() })
			userID := createTestUser(t, app)
			stale, err := app.FindRecordById("users", userID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.prepare != nil {
				tc.prepare(stale)
				if err := app.Save(stale); err != nil {
					t.Fatal(err)
				}
			}
			if err := updateTestGatewayUser(app, userID, tc.edit); err != nil {
				t.Fatal(err)
			}
			current, err := app.FindRecordById("users", userID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.enabled {
				createGatewaySession(t, app, userID, "new-session", time.Now().Add(time.Hour), nil)
			}

			stale.Set("name", "Updated profile")
			if err := app.Save(stale); err != nil {
				t.Fatalf("save unrelated edit: %v", err)
			}
			saved, err := app.FindRecordById("users", userID)
			if err != nil {
				t.Fatal(err)
			}
			if !saved.ValidatePassword(tc.password) {
				t.Error("unrelated save overwrote the current password")
			}
			if saved.GetBool("enabled") != tc.enabled {
				t.Errorf("enabled = %v, want %v", saved.GetBool("enabled"), tc.enabled)
			}
			if saved.TokenKey() != current.TokenKey() {
				t.Error("unrelated save changed the current token key")
			}
			if saved.Email() != current.Email() {
				t.Error("unrelated save overwrote the current email")
			}
			if saved.GetString("name") != "Updated profile" {
				t.Error("unrelated update was not saved")
			}
			if tc.enabled {
				assertGatewaySessionRevoked(t, app, "new-session", false)
			}
		})
	}
}

func TestGatewayReenableAndRepeatDisableRevokeLegacySessions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		edit    func(context.Context, core.App, string) error
		enabled bool
		revoked bool
	}{
		{
			name: "direct re-enable",
			edit: func(_ context.Context, app core.App, userID string) error {
				return updateTestGatewayUser(app, userID, func(record *core.Record) {
					record.Set("enabled", true)
				})
			},
			enabled: true,
			revoked: true,
		},
		{
			name: "repeat control plane disable",
			edit: func(ctx context.Context, app core.App, userID string) error {
				return controlplane.SetUserEnabled(ctx, app, userID, false)
			},
			revoked: true,
		},
		{
			name: "unrelated disabled account edit",
			edit: func(_ context.Context, app core.App, userID string) error {
				return updateTestGatewayUser(app, userID, func(record *core.Record) {
					record.Set("name", "Updated profile")
				})
			},
		},
		{
			name: "rolled-back re-enable",
			edit: func(_ context.Context, app core.App, userID string) error {
				rollback := errors.New("roll back re-enable")
				err := app.RunInTransaction(func(txApp core.App) error {
					if err := updateTestGatewayUser(txApp, userID, func(record *core.Record) {
						record.Set("enabled", true)
					}); err != nil {
						return err
					}
					record, err := txApp.FindFirstRecordByData("gateway_sessions", "gateway_token_hash", "legacy-session")
					if err != nil {
						return err
					}
					if record.GetDateTime("revoked_at").IsZero() {
						return errors.New("revocation missing inside the re-enable transaction")
					}
					return rollback
				})
				if errors.Is(err, rollback) {
					return nil
				}
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newProductionGatewayApp(t)
			t.Cleanup(func() { _ = app.ClearBootstrap() })
			userID := createTestUser(t, app)
			createGatewaySession(t, app, userID, "legacy-session", time.Now().Add(time.Hour), nil)
			if err := app.ClearBootstrap(); err != nil {
				t.Fatal(err)
			}
			legacy := pocketbase.NewWithConfig(pocketbase.Config{DefaultDataDir: app.DataDir()})
			t.Cleanup(func() { _ = legacy.ClearBootstrap() })
			if err := legacy.Bootstrap(); err != nil {
				t.Fatal(err)
			}
			if err := updateTestGatewayUser(legacy, userID, func(record *core.Record) {
				record.Set("enabled", false)
			}); err != nil {
				t.Fatal(err)
			}
			if err := legacy.ClearBootstrap(); err != nil {
				t.Fatal(err)
			}
			if err := app.Bootstrap(); err != nil {
				t.Fatal(err)
			}
			assertGatewaySessionRevoked(t, app, "legacy-session", false)

			if err := tc.edit(t.Context(), app, userID); err != nil {
				t.Errorf("edit legacy user: %v", err)
			}
			assertGatewaySessionRevoked(t, app, "legacy-session", tc.revoked)
			record, err := app.FindRecordById("users", userID)
			if err != nil {
				t.Fatal(err)
			}
			if record.GetBool("enabled") != tc.enabled {
				t.Errorf("enabled = %v, want %v", record.GetBool("enabled"), tc.enabled)
			}
			session, err := pbstore.New(app).FindSessionByTokenHash(t.Context(), "legacy-session")
			if tc.enabled {
				if err != nil || session == nil || session.Active(time.Now()) {
					t.Errorf("legacy session after re-enable = (%v, %v), want an inactive session", session, err)
				}
			} else if session != nil || !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("disabled user's legacy session = (%v, %v), want (nil, ErrNotFound)", session, err)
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
	var edited *core.Record

	err := app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("users", userID)
		if err != nil {
			return err
		}
		edited = record
		edited.SetPassword("rolled-back-password")
		if err := txApp.Save(edited); err != nil {
			return err
		}
		record, err = txApp.FindFirstRecordByData("gateway_sessions", "gateway_token_hash", "rollback-session")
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

	edited.Set("name", "Updated profile")
	if err := app.Save(edited); err != nil {
		t.Fatalf("save unrelated edit after rollback: %v", err)
	}
	record, err := app.FindRecordById("users", userID)
	if err != nil {
		t.Fatal(err)
	}
	if !record.ValidatePassword("test-pass") {
		t.Error("reusing the record restored a rolled-back password")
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
		setup  func(*testing.T, core.App, string) *core.Record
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
			name: "reused record after disable and re-enable",
			setup: func(t *testing.T, app core.App, userID string) *core.Record {
				t.Helper()
				record, err := app.FindRecordById("users", userID)
				if err != nil {
					t.Fatal(err)
				}
				record.SetEmail("updated@example.test")
				if err := app.Save(record); err != nil {
					t.Fatal(err)
				}
				return record
			},
			edit: func(ctx context.Context, app core.App, userID string) error {
				if err := controlplane.SetUserEnabled(ctx, app, userID, false); err != nil {
					return err
				}
				return controlplane.SetUserEnabled(ctx, app, userID, true)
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
			var reused *core.Record
			if tc.setup != nil {
				reused = tc.setup(t, app, userID)
			}
			store := &pausedGatewayAuthentication{
				Store:         pbstore.New(app),
				authenticated: make(chan error, 1),
				resume:        make(chan struct{}),
			}
			t.Cleanup(func() { store.CloseAudits(context.Background()) })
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
			if editErr == nil && reused != nil {
				reused.Set("name", "Updated profile")
				editErr = app.Save(reused)
			}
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

func (s *pausedGatewayAuthentication) AuthenticateGatewayUser(ctx context.Context, username, password string) (*domain.GatewayUser, error) {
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
