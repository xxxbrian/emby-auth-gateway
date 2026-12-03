package pbstore

import (
	"context"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// BindGatewayUserSessionRevocation couples gateway-user credential edits and session revocation.
func BindGatewayUserSessionRevocation(app core.App) {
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
			const passwordHash = core.FieldNamePassword + ":hash"
			passwordChanged := previous.GetString(passwordHash) != e.Record.GetString(passwordHash)
			disabled := previous.GetBool("enabled") && !e.Record.GetBool("enabled")
			revoke := passwordChanged || disabled
			switch {
			case revoke:
				e.Record.RefreshTokenKey()
			case e.Record.TokenKey() != previous.TokenKey() && e.Record.TokenKey() == e.Record.Original().TokenKey():
				e.Record.SetTokenKey(previous.TokenKey())
			}
			if err := e.Next(); err != nil || !revoke {
				return err
			}
			_, err = RevokeUserSessions(e.Context, txApp, e.Record.Id)
			return err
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
