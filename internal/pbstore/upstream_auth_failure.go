package pbstore

import (
	"context"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
)

// RecordUpstreamAuthFailure writes a redacted status for the attempted configuration.
func (s *Store) RecordUpstreamAuthFailure(ctx context.Context, expected *gateway.UpstreamRuntime, attemptedAt time.Time, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if expected == nil || attemptedAt.IsZero() || message == "" {
		return gateway.ErrBadRequest
	}
	err := s.app.RunInTransaction(func(tx core.App) error {
		current, err := matchUpstreamAuthConfiguration(ctx, tx, expected)
		if err != nil {
			return err
		}
		at := attemptedAt.UTC().Truncate(time.Millisecond)
		if current.Source.LastLoginAt != nil && current.Source.LastLoginAt.After(at) {
			return gateway.ErrUpstreamAuthConflict
		}
		_, err = tx.DB().Update("upstream_sources", dbx.Params{
			"last_login_at": at.Format(types.DefaultDateLayout), "last_login_error": message,
			"updated": dbx.NewExp(nextUpstreamUpdated),
		}, dbx.HashExp{"id": expected.Source.ID, "key": "default", "auth_generation_id": expected.Source.AuthGenerationID}).WithContext(ctx).Execute()
		if err != nil {
			return err
		}
		return ctx.Err()
	})
	return classifyUpstreamStoreError(ctx, err)
}

func matchUpstreamAuthConfiguration(ctx context.Context, tx core.App, expected *gateway.UpstreamRuntime) (*gateway.UpstreamRuntime, error) {
	current, err := loadDefaultUpstreamRuntime(ctx, tx, tx.ConcurrentDB())
	if err != nil {
		return nil, err
	}
	if current.Source.ID != expected.Source.ID {
		return nil, gateway.ErrUpstreamNotFound
	}
	if !current.MatchesAuthConfiguration(expected) {
		return nil, gateway.ErrUpstreamAuthConflict
	}
	return current, nil
}
