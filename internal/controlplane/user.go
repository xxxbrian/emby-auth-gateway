package controlplane

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// ErrUserExists is returned when CreateUser is called for an existing username.
var ErrUserExists = errors.New("user already exists")

// ErrInvalidSyntheticUserID is returned when a new user is supplied an invalid ID.
var ErrInvalidSyntheticUserID = errors.New("synthetic_user_id must be 32 lowercase hexadecimal characters")

var syntheticUserIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// UpsertUserInput creates or updates a gateway user by username.
type UpsertUserInput struct {
	Username        string
	Password        string
	SyntheticUserID string
	// Enabled defaults true on create; ignored on update.
}

// UpsertUser creates a gateway user or updates the password for an existing username.
// Username and synthetic_user_id are immutable after create; a synthetic ID mismatch returns an error.
// Intended for CLI setup (pbsetup); admin create paths must use CreateUser instead.
func UpsertUser(ctx context.Context, app core.App, in UpsertUserInput) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	username, password, syntheticID, err := normalizeUserInput(in)
	if err != nil {
		return err
	}
	return app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindFirstRecordByData("users", "username", username)
		if err != nil {
			return createUserRecord(txApp, username, password, syntheticID)
		}
		existing := record.GetString("synthetic_user_id")
		requested := strings.TrimSpace(syntheticID)
		if existing != "" && syntheticID != "" && existing != requested {
			return fmt.Errorf("synthetic_user_id mismatch for user %q: stored %q, requested %q", username, existing, requested)
		}
		record.SetEmail(internalEmail(username))
		if !record.ValidatePassword(password) {
			record.SetPassword(password)
		}
		record.SetVerified(true)
		if existing == "" && requested != "" {
			record.Set("synthetic_user_id", requested)
		}
		return txApp.Save(record)
	})
}

// CreateUser creates a gateway user. It fails with ErrUserExists if the username already exists
// and never updates an existing user's password.
func CreateUser(ctx context.Context, app core.App, in UpsertUserInput) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	username, password, syntheticID, err := normalizeUserInput(in)
	if err != nil {
		return err
	}
	return app.RunInTransaction(func(txApp core.App) error {
		_, err := txApp.FindFirstRecordByData("users", "username", username)
		if err == nil {
			return ErrUserExists
		}
		// Not-found is the create path; any other lookup error is operational.
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return createUserRecord(txApp, username, password, syntheticID)
	})
}

func normalizeUserInput(in UpsertUserInput) (username, password, syntheticID string, err error) {
	username = strings.TrimSpace(in.Username)
	password = in.Password
	syntheticID = in.SyntheticUserID
	if username == "" || password == "" {
		return "", "", "", fmt.Errorf("username and password are required")
	}
	return username, password, syntheticID, nil
}

func createUserRecord(txApp core.App, username, password, syntheticID string) error {
	if syntheticID == "" {
		var value [16]byte
		rand.Read(value[:])
		syntheticID = hex.EncodeToString(value[:])
	} else if !syntheticUserIDPattern.MatchString(syntheticID) {
		return ErrInvalidSyntheticUserID
	}
	collection, findErr := txApp.FindCollectionByNameOrId("users")
	if findErr != nil {
		return findErr
	}
	record := core.NewRecord(collection)
	record.Set("username", username)
	record.SetEmail(internalEmail(username))
	record.SetPassword(password)
	record.SetVerified(true)
	record.Set("synthetic_user_id", syntheticID)
	record.Set("enabled", true)
	return txApp.Save(record)
}

// SetUserEnabled sets the enabled flag for a gateway user.
// When disabling, all non-revoked sessions for that user are revoked in the same transaction.
func SetUserEnabled(ctx context.Context, app core.App, userID string, enabled bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return fmt.Errorf("user id is required")
	}
	return app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("users", userID)
		if err != nil {
			return err
		}
		repeatDisable := !enabled && !record.GetBool("enabled")
		record.Set("enabled", enabled)
		if err := txApp.SaveWithContext(ctx, record); err != nil {
			return err
		}
		if repeatDisable {
			if _, err := revokeUserSessionsTx(ctx, txApp, userID); err != nil {
				return err
			}
		}
		return nil
	})
}

// ResetUserPassword sets a new password for a gateway user and revokes all sessions.
func ResetUserPassword(ctx context.Context, app core.App, userID, password string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return fmt.Errorf("user id is required")
	}
	if password == "" {
		return fmt.Errorf("password is required")
	}
	return app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("users", userID)
		if err != nil {
			return err
		}
		record.SetPassword(password)
		return txApp.SaveWithContext(ctx, record)
	})
}

// RevokeUserSessions revokes all non-revoked gateway sessions for a user.
func RevokeUserSessions(ctx context.Context, app core.App, userID string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return 0, fmt.Errorf("user id is required")
	}
	var count int
	err := app.RunInTransaction(func(txApp core.App) error {
		var err error
		count, err = revokeUserSessionsTx(ctx, txApp, userID)
		return err
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// RevokeSessionByID revokes a single gateway session by record id.
func RevokeSessionByID(ctx context.Context, app core.App, sessionID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return fmt.Errorf("session id is required")
	}
	return app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindRecordById("gateway_sessions", sessionID)
		if err != nil {
			return err
		}
		if !record.GetDateTime("revoked_at").IsZero() {
			return nil
		}
		record.Set("revoked_at", time.Now().UTC())
		return txApp.Save(record)
	})
}

func revokeUserSessionsTx(ctx context.Context, txApp core.App, userID string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	records, err := txApp.FindRecordsByFilter(
		"gateway_sessions",
		"gateway_user = {:user} && revoked_at = ''",
		"",
		0,
		0,
		dbx.Params{"user": userID},
	)
	if err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	for _, record := range records {
		record.Set("revoked_at", now)
		if err := txApp.SaveWithContext(ctx, record); err != nil {
			return 0, err
		}
	}
	return len(records), ctx.Err()
}

func internalEmail(username string) string {
	replacer := strings.NewReplacer("@", "_at_", " ", "_", "/", "_", "\\", "_")
	return strings.ToLower(replacer.Replace(username)) + "@gateway.local"
}
