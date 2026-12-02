package controlplane

import (
	"context"
	"errors"
	"testing"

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

func TestCreateUserFailsIfExistsWithoutChangingPassword(t *testing.T) {
	app := newTestApp(t)
	in := UpsertUserInput{
		Username:        "alice",
		Password:        "first-password",
		SyntheticUserID: "0123456789abcdef0123456789abcdef",
	}
	if err := CreateUser(context.Background(), app, in); err != nil {
		t.Fatalf("first create: %v", err)
	}
	rec, err := app.FindFirstRecordByData("users", "username", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if !rec.ValidatePassword("first-password") {
		t.Fatal("expected first password to validate")
	}
	hash := rec.GetString("password")

	err = CreateUser(context.Background(), app, UpsertUserInput{
		Username:        "alice",
		Password:        "second-password",
		SyntheticUserID: "fedcba9876543210fedcba9876543210",
	})
	if !errors.Is(err, ErrUserExists) {
		t.Fatalf("second create: got %v, want ErrUserExists", err)
	}

	rec, err = app.FindFirstRecordByData("users", "username", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if rec.GetString("password") != hash {
		t.Fatal("password hash changed on duplicate create")
	}
	if !rec.ValidatePassword("first-password") {
		t.Fatal("original password no longer validates")
	}
	if rec.ValidatePassword("second-password") {
		t.Fatal("second password must not have been applied")
	}
	if rec.GetString("synthetic_user_id") != in.SyntheticUserID {
		t.Fatalf("synthetic id changed: %q", rec.GetString("synthetic_user_id"))
	}
}

func TestUpsertUserPreservesLegacySyntheticID(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatal(err)
	}
	rec := core.NewRecord(users)
	rec.Set("username", "bob")
	rec.SetEmail("bob@gateway.local")
	rec.SetPassword("first-password")
	const legacyID = "synthetic-bob"
	rec.Set("synthetic_user_id", legacyID)
	if err := app.Save(rec); err != nil {
		t.Fatal(err)
	}

	for _, step := range []struct{ id, password, wantPassword string }{
		{legacyID, "second-password", "second-password"},
		{"", "third-password", "third-password"},
		{"0123456789abcdef0123456789abcdef", "other-password", "third-password"},
	} {
		in := UpsertUserInput{Username: "bob", Password: step.password, SyntheticUserID: step.id}
		if err := UpsertUser(t.Context(), app, in); (err == nil) != (step.password == step.wantPassword) {
			t.Fatalf("upsert with ID %q returned %v", step.id, err)
		}
		updated, err := app.FindRecordById("users", rec.Id)
		if err != nil {
			t.Fatal(err)
		}
		if !updated.ValidatePassword(step.wantPassword) || updated.GetBool("enabled") || updated.GetString("synthetic_user_id") != legacyID {
			t.Fatalf("unexpected user state after upsert with ID %q", step.id)
		}
	}
}
