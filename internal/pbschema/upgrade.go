package pbschema

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

const upgradeBackupPrefix = "pre-0-13-3-schema-"

var v0126Names = append([]string{playbackEventsName}, requiredNames...)

func upgradeV0126(app core.App, snapshot *collectionSnapshot) error {
	if err := validateV0126Snapshot(app, snapshot); err != nil {
		return fmt.Errorf("refusing schema upgrade: %w", err)
	}
	backup := upgradeBackupPrefix + time.Now().UTC().Format("20060102t150405.000000000z") + ".zip"
	if err := app.CreateBackup(context.Background(), backup); err != nil {
		return fmt.Errorf("refusing schema upgrade: backup failed: %w", err)
	}
	if err := app.RunInTransaction(applyV0126Upgrade); err != nil {
		return fmt.Errorf("schema upgrade failed (backup %s): %w", backup, err)
	}
	app.Logger().Info("Upgraded gateway schema to 0.13.3", "backup", backup)
	return nil
}

func applyV0126Upgrade(tx core.App) error {
	before, err := loadCollections(tx)
	if err != nil {
		return err
	}
	if before.byName[playbackEventsName] == nil {
		return validateSnapshot(tx, before)
	}
	if err := validateV0126Snapshot(tx, before); err != nil {
		return err
	}
	if err := tx.Delete(before.byName[playbackEventsName]); err != nil {
		return fmt.Errorf("delete %s: %w", playbackEventsName, err)
	}
	ids := map[string]string{
		"users": before.byName["users"].Id, "upstream_sources": before.byName["upstream_sources"].Id,
	}
	for _, want := range collections(ids) {
		current := before.byName[want.Name]
		if collectionEqual(current, want) {
			continue
		}
		if current.Name == "metric_rollups" {
			current.Fields.RemoveByName("userdata_fails")
			current.Fields.RemoveByName("overlay_fails")
		}
		current.Indexes = want.Indexes
		if err := tx.Save(current); err != nil {
			return fmt.Errorf("update %s: %w", current.Name, err)
		}
	}
	after, err := loadCollections(tx)
	if err != nil {
		return err
	}
	for name, old := range before.byName {
		if old.IsView() && (after.byName[name] == nil || old.Fields.String() != after.byName[name].Fields.String()) {
			return fmt.Errorf("%w: schema upgrade would change custom view collection %q", ErrUnsupportedSchema, name)
		}
	}
	return validateSnapshot(tx, after)
}

func validateV0126Snapshot(app core.App, snapshot *collectionSnapshot) error {
	if err := validateSchema(app, snapshot, v0126Names, v0126Collections); err != nil {
		return err
	}
	var dependent string
	query := `SELECT coalesce((
		SELECT name FROM sqlite_schema WHERE type = 'trigger' AND tbl_name = {:table} COLLATE NOCASE
		UNION ALL
		SELECT tbl.name FROM sqlite_schema AS tbl JOIN pragma_foreign_key_list(tbl.name) AS fk
		WHERE tbl.type = 'table' AND fk."table" = {:table} COLLATE NOCASE
		LIMIT 1
	), '')`
	if err := app.DB().NewQuery(query).Bind(dbx.Params{"table": playbackEventsName}).Row(&dependent); err != nil {
		return fmt.Errorf("check dependencies of %s: %w", playbackEventsName, err)
	}
	if dependent != "" {
		return fmt.Errorf("%w: custom database object %q depends on %s", ErrUnsupportedSchema, dependent, playbackEventsName)
	}
	return nil
}

func v0126Collections(ids map[string]string) []*core.Collection {
	previous := collections(ids)
	for _, collection := range previous {
		switch collection.Name {
		case "gateway_sessions":
			collection.RemoveIndex("idx_gateway_sessions_expires")
			collection.RemoveIndex("idx_gateway_sessions_revoked")
			collection.RemoveIndex("idx_gateway_sessions_created")
			collection.RemoveIndex("idx_gateway_sessions_user_created")
		case "audit_logs":
			collection.RemoveIndex("idx_audit_logs_created")
		case "user_item_data":
			collection.RemoveIndex("idx_user_item_data_gateway_updated")
		case "metric_rollups":
			collection.Fields.AddAt(slices.Index(collection.Fields.FieldNames(), "bytes_in"),
				&core.NumberField{Name: "userdata_fails", OnlyInt: true},
				&core.NumberField{Name: "overlay_fails", OnlyInt: true})
		case "playback_sessions":
			collection.AddIndex("idx_playback_sessions_started", false, "started_at", "")
			collection.AddIndex("idx_playback_sessions_user", false, "user_id, started_at", "")
			collection.AddIndex("idx_playback_sessions_item", false, "item_id", "")
		case "media_streams":
			collection.AddIndex("idx_media_streams_completed", false, "completed_at", "")
			collection.AddIndex("idx_media_streams_user", false, "user_id, completed_at", "")
			collection.AddIndex("idx_media_streams_item", false, "item_id", "")
		}
	}
	return append(previous, legacyPlaybackEvents(ids["users"]))
}

func legacyPlaybackEvents(userID string) *core.Collection {
	collection := base(playbackEventsName)
	collection.Fields.Add(
		rel("gateway_user", userID, true),
		&core.TextField{Name: "synthetic_user_id", Max: 80},
		&core.TextField{Name: "item_id", Required: true, Max: 80},
		&core.TextField{Name: "item_name", Max: 255},
		&core.SelectField{Name: "event", Required: true, Values: []string{"playing", "progress", "stopped"}},
		&core.NumberField{Name: "playback_position_ticks", OnlyInt: true},
		&core.BoolField{Name: "played"},
		&core.NumberField{Name: "played_percentage"},
		&core.TextField{Name: "remote_ip", Max: 80},
		&core.DateField{Name: "occurred_at", Required: true},
		&core.AutodateField{Name: "created", OnCreate: true},
	)
	collection.AddIndex("idx_playback_events_gateway_item", false, "gateway_user, item_id", "")
	return collection
}
