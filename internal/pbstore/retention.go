package pbstore

import (
	"context"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/tools/types"
)

// PruneGatewaySessions deletes sessions expired or revoked more than seven days ago.
func (s *Store) PruneGatewaySessions(ctx context.Context, now time.Time) error {
	cutoff := cleanupDateCeiling(now.Add(-7 * 24 * time.Hour))
	_, err := s.app.DB().NewQuery("delete from gateway_sessions where expires_at < {:cutoff} or (revoked_at is not null and revoked_at != '' and revoked_at < {:cutoff})").
		WithContext(ctx).Bind(dbx.Params{"cutoff": cutoff}).Execute()
	return err
}

// PruneAuditLogs deletes audit rows older than retentionDays. Nonpositive values use 30 days.
func (s *Store) PruneAuditLogs(ctx context.Context, now time.Time, retentionDays int) error {
	if retentionDays <= 0 {
		retentionDays = 30
	}
	// The setting can exceed time.Duration's range. If the cutoff predates
	// year one, every stored row is within the retention window.
	daysSinceYearOne := (now.Unix() - time.Time{}.Unix()) / 86400
	if int64(retentionDays) > daysSinceYearOne {
		return nil
	}
	cutoff := cleanupDateCeiling(now.UTC().AddDate(0, 0, -retentionDays))
	_, err := s.app.DB().NewQuery("delete from audit_logs where created < {:cutoff}").
		WithContext(ctx).Bind(dbx.Params{"cutoff": cutoff}).Execute()
	return err
}

func cleanupDateCeiling(at time.Time) string {
	return at.UTC().Add(time.Millisecond - time.Nanosecond).Format(types.DefaultDateLayout)
}
