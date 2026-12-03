package pbstore

import (
	"context"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

const (
	gatewayUserCredentialBaseline = "@pbInternalGatewayUserCredentials"
	gatewayUserPasswordHash       = core.FieldNamePassword + ":hash"
)

type gatewayUserCredentials struct {
	passwordHash string
	email        string
	enabled      bool
}

func credentialsFromRecord(record *core.Record) gatewayUserCredentials {
	return gatewayUserCredentials{
		passwordHash: record.GetString(gatewayUserPasswordHash),
		email:        record.Email(),
		enabled:      record.GetBool("enabled"),
	}
}

// preserveUnchangedGatewayCredentials uses a record-local baseline because PocketBase's Original
// retains the initial read even when the same record is saved again.
func preserveUnchangedGatewayCredentials(record, stored *core.Record) bool {
	baseline, ok := record.GetRaw(gatewayUserCredentialBaseline).(gatewayUserCredentials)
	if !ok {
		baseline = credentialsFromRecord(record.Original())
	}
	current, persisted := credentialsFromRecord(record), credentialsFromRecord(stored)
	if current.passwordHash == baseline.passwordHash {
		record.SetRaw(core.FieldNamePassword, stored.GetRaw(core.FieldNamePassword))
		baseline.passwordHash = persisted.passwordHash
	}
	if current.email == baseline.email {
		record.SetEmail(persisted.email)
		baseline.email = persisted.email
	}
	if current.enabled == baseline.enabled {
		record.Set("enabled", persisted.enabled)
		baseline.enabled = persisted.enabled
	}
	record.SetRaw(gatewayUserCredentialBaseline, baseline)
	record.SetTokenKey(stored.TokenKey())
	return record.GetString(gatewayUserPasswordHash) != persisted.passwordHash || record.GetBool("enabled") != persisted.enabled
}

// BindGatewayUserSessionRevocation couples gateway-user credential edits and session revocation.
// PocketBase also rotates the token key on email edits, invalidating pending logins.
func BindGatewayUserSessionRevocation(app core.App) {
	app.OnRecordCreateExecute("users").BindFunc(func(e *core.RecordEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		e.Record.SetRaw(gatewayUserCredentialBaseline, credentialsFromRecord(e.Record))
		return nil
	})
	app.OnRecordUpdate("users").BindFunc(func(e *core.RecordEvent) error {
		if err := e.Context.Err(); err != nil {
			return err
		}
		return e.App.RunInTransaction(func(txApp core.App) error {
			originalApp := e.App
			e.App = txApp
			defer func() { e.App = originalApp }()

			previous, err := txApp.FindRecordById(e.Record.Collection(), e.Record.Id)
			if err != nil {
				return err
			}
			revoke := preserveUnchangedGatewayCredentials(e.Record, previous)
			if revoke {
				e.Record.RefreshTokenKey()
			}
			if err := e.Next(); err != nil {
				return err
			}
			if revoke {
				if _, err := RevokeUserSessions(e.Context, txApp, e.Record.Id); err != nil {
					return err
				}
			}
			e.Record.SetRaw(gatewayUserCredentialBaseline, credentialsFromRecord(e.Record))
			return nil
		})
	})
}

// RevokeUserSessions marks the user's unrevoked session rows in one transaction.
func RevokeUserSessions(ctx context.Context, app core.App, userID string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var count int
	err := app.RunInTransaction(func(txApp core.App) error {
		records, err := txApp.FindAllRecords("gateway_sessions", dbx.HashExp{"gateway_user": userID, "revoked_at": ""})
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		for _, record := range records {
			record.Set("revoked_at", now)
			if err := txApp.SaveWithContext(ctx, record); err != nil {
				return err
			}
		}
		count = len(records)
		return ctx.Err()
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}
