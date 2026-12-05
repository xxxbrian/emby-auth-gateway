package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/controlplane"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
)

func newProductionGatewayApp(t *testing.T) *pocketbase.PocketBase {
	t.Helper()
	t.Chdir(t.TempDir())
	app := newGatewayApp()
	if err := app.Bootstrap(); err != nil {
		t.Fatal(err)
	}
	return app
}

func TestProductionBootstrapInitializesAndValidatesSchema(t *testing.T) {
	app := newProductionGatewayApp(t)
	if _, err := app.FindCollectionByNameOrId("upstream_endpoints"); err != nil {
		t.Fatalf("fresh bootstrap did not initialize schema: %v", err)
	}
	if err := app.ClearBootstrap(); err != nil {
		t.Fatalf("reset fresh app: %v", err)
	}

	reopened := newGatewayApp()
	if err := reopened.Bootstrap(); err != nil {
		t.Fatalf("repeated bootstrap: %v", err)
	}
	t.Cleanup(func() { _ = reopened.ClearBootstrap() })
	if _, err := reopened.FindCollectionByNameOrId("upstream_endpoints"); err != nil {
		t.Fatalf("repeated bootstrap lost schema: %v", err)
	}
}

func TestProductionBootstrapRejectsPartialSchemaWithoutRepair(t *testing.T) {
	app := newProductionGatewayApp(t)
	collection, err := app.FindCollectionByNameOrId("upstream_endpoints")
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Delete(collection); err != nil {
		t.Fatalf("delete fixture collection: %v", err)
	}
	if err := app.ClearBootstrap(); err != nil {
		t.Fatalf("reset fixture app: %v", err)
	}

	reopened := newGatewayApp()
	if err := reopened.Bootstrap(); err == nil {
		t.Fatal("partial schema bootstrap succeeded")
	}
	_ = reopened.ClearBootstrap()

	checker := pocketbase.New()
	if err := checker.Bootstrap(); err != nil {
		t.Fatalf("bootstrap checker: %v", err)
	}
	t.Cleanup(func() { _ = checker.ClearBootstrap() })
	if _, err := checker.FindCollectionByNameOrId("upstream_endpoints"); err == nil {
		t.Fatal("partial schema was repaired")
	}
}

func TestVersionCommandPrintsBuildMetadata(t *testing.T) {
	cmd := newVersionCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute version command: %v", err)
	}
	text := out.String()
	for _, want := range []string{"version:", "commit:", "date:"} {
		if !strings.Contains(text, want) {
			t.Fatalf("version output missing %q: %s", want, text)
		}
	}
}

func TestCleanupGatewaySessionsKeepsOnlyRecentActiveOrRevokedSessions(t *testing.T) {
	app := newProductionGatewayApp(t)

	userID := createTestUser(t, app)
	now := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)
	createGatewaySession(t, app, userID, "expired-old", now.Add(-8*24*time.Hour), nil)
	revokedOld := now.Add(-8 * 24 * time.Hour)
	createGatewaySession(t, app, userID, "revoked-old", now.Add(24*time.Hour), &revokedOld)
	revokedRecent := now.Add(-6 * 24 * time.Hour)
	createGatewaySession(t, app, userID, "revoked-recent", now.Add(24*time.Hour), &revokedRecent)
	createGatewaySession(t, app, userID, "active", now.Add(24*time.Hour), nil)

	if err := cleanupGatewaySessions(app, now); err != nil {
		t.Fatalf("cleanup gateway sessions: %v", err)
	}

	records, err := app.FindAllRecords("gateway_sessions")
	if err != nil {
		t.Fatalf("query gateway sessions: %v", err)
	}
	remaining := map[string]bool{}
	for _, record := range records {
		remaining[record.GetString("gateway_token_hash")] = true
	}
	if len(remaining) != 2 || !remaining["revoked-recent"] || !remaining["active"] {
		t.Fatalf("remaining gateway sessions = %#v, want revoked-recent and active", remaining)
	}
}

func createTestUser(t *testing.T, app core.App) string {
	t.Helper()
	return createTestUserWithName(t, app, "alice", "gateway-user")
}

func createTestUserWithName(t *testing.T, app core.App, username, syntheticUserID string) string {
	t.Helper()
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatalf("find users: %v", err)
	}
	record := core.NewRecord(users)
	record.Set("username", username)
	record.Set("email", username+"@example.com")
	record.Set("synthetic_user_id", syntheticUserID)
	record.Set("enabled", true)
	record.SetPassword("test-pass")
	if err := app.Save(record); err != nil {
		t.Fatalf("save user: %v", err)
	}
	return record.Id
}

func createGatewaySession(t *testing.T, app core.App, userID, tokenHash string, expiresAt time.Time, revokedAt *time.Time) {
	t.Helper()
	sessions, err := app.FindCollectionByNameOrId("gateway_sessions")
	if err != nil {
		t.Fatalf("find gateway_sessions: %v", err)
	}
	record := core.NewRecord(sessions)
	record.Set("gateway_token_hash", tokenHash)
	record.Set("gateway_user", userID)
	record.Set("gateway_username", "alice")
	record.Set("synthetic_user_id", "gateway-user")
	record.Set("expires_at", expiresAt)
	if revokedAt != nil {
		record.Set("revoked_at", *revokedAt)
	}
	if err := app.Save(record); err != nil {
		t.Fatalf("save gateway session: %v", err)
	}
}

func TestBindTranscodeSessionRetirement(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		if os.Getenv("GATEWAY_REQUIRE_FFMPEG_TESTS") == "1" {
			t.Fatal(err)
		}
		t.Skip("ffmpeg unavailable")
	}
	app := newProductionGatewayApp(t)
	t.Cleanup(func() { _ = app.ClearBootstrap() })
	audio, err := transcode.New(context.Background(), transcode.Config{CacheDir: t.TempDir(), Workers: 1, CacheBytes: 16 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = audio.Close() })
	bindTranscodeSessionRetirement(app, audio)

	aliceID := createTestUserWithName(t, app, "alice", "11111111111111111111111111111111")
	bobID := createTestUserWithName(t, app, "bob", "22222222222222222222222222222222")
	exp := time.Now().UTC().Add(time.Hour)
	createGatewaySession(t, app, aliceID, "alice-s1", exp, nil)
	createGatewaySession(t, app, aliceID, "alice-s2", exp, nil)
	createGatewaySession(t, app, bobID, "bob-s1", exp, nil)

	src := transcode.Source{
		Media: transcode.MediaSource{ID: "src", Container: "mkv", Size: 64},
		Open: func(ctx context.Context, _, _ int64) (io.ReadCloser, context.Context, error) {
			return io.NopCloser(strings.NewReader("")), ctx, nil
		},
	}
	plan := transcode.Plan{Container: "mp4", AudioCodec: "copy", AudioChannels: 2}
	create := func(owner string) string {
		id, err := audio.Create(transcode.Identity{Owner: owner, ItemID: "item"}, src, plan, 0)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	jobA1, jobA2, jobB1 := create("alice-s1"), create("alice-s2"), create("bob-s1")

	// Rolled-back revocation must not retire active jobs.
	s1, err := app.FindFirstRecordByData("gateway_sessions", "gateway_token_hash", "alice-s1")
	if err != nil {
		t.Fatal(err)
	}
	rollbackErr := errors.New("abort transaction")
	if err := app.RunInTransaction(func(txApp core.App) error {
		rec, err := txApp.FindRecordById("gateway_sessions", s1.Id)
		if err != nil {
			return err
		}
		rec.Set("revoked_at", time.Now().UTC())
		if err := txApp.Save(rec); err != nil {
			return err
		}
		return rollbackErr
	}); !errors.Is(err, rollbackErr) || !audio.OwnsItem("alice-s1", jobA1, "item") {
		t.Fatalf("rollback tx err=%v jobA1Owned=%v", err, audio.OwnsItem("alice-s1", jobA1, "item"))
	}

	// Single-session revocation retires only alice-s1; user disable retires alice-s2 without touching bob.
	if err := controlplane.RevokeSessionByID(context.Background(), app, s1.Id); err != nil {
		t.Fatal(err)
	}
	if audio.OwnsItem("alice-s1", jobA1, "item") || !audio.OwnsItem("alice-s2", jobA2, "item") || !audio.OwnsItem("bob-s1", jobB1, "item") {
		t.Fatal("single-session revocation did not isolate owner")
	}
	if err := controlplane.SetUserEnabled(context.Background(), app, aliceID, false); err != nil {
		t.Fatal(err)
	}
	if audio.OwnsItem("alice-s2", jobA2, "item") || !audio.OwnsItem("bob-s1", jobB1, "item") {
		t.Fatal("user disable did not retire remaining session without touching peer")
	}
}
