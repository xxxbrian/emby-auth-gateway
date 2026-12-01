package pbschema

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

// UpgradeBackupPrefix names the automatic backup taken before the 0.12.6
// transitional schema upgrade. Backups appear in PocketBase's backup list.
const UpgradeBackupPrefix = "pre-0-12-6-schema-"

// createUpgradeBackup is replaceable in tests.
var createUpgradeBackup = func(app core.App, now time.Time) (string, error) {
	name := UpgradeBackupPrefix + strings.ToLower(now.UTC().Format("20060102t150405z")) + ".zip"
	if err := app.CreateBackup(context.Background(), name); err != nil {
		return "", err
	}
	return name, nil
}

// upgradeLegacy is the single 0.12.6 transitional step: it accepts only an
// exact v0.6.0-final schema, takes a full backup, then adds the history
// collections and validates the complete canonical schema in one transaction.
// 0.13.0 removes this function and accepts only the complete schema.
func upgradeLegacy(app core.App, snapshot *collectionSnapshot) error {
	if err := validateLegacySnapshot(app, snapshot); err != nil {
		return fmt.Errorf("refusing schema upgrade: %w", err)
	}
	backup, err := createUpgradeBackup(app, time.Now())
	if err != nil {
		return fmt.Errorf("refusing schema upgrade: backup failed: %w", err)
	}
	err = app.RunInTransaction(func(tx core.App) error {
		snapshot, err := loadCollections(tx)
		if err != nil {
			return err
		}
		state, err := classify(tx, snapshot)
		if err != nil {
			return err
		}
		switch state {
		case existingSchema:
			return validateSnapshot(tx, snapshot)
		case legacySchema:
		default:
			return errors.New("schema changed during upgrade")
		}
		if err := validateLegacySnapshot(tx, snapshot); err != nil {
			return err
		}
		reserved := freshReservedNames(snapshot)
		for _, collection := range historyCollections() {
			assignFreshID(collection, reserved)
			if err := tx.Save(collection); err != nil {
				return fmt.Errorf("create %s: %w", collection.Name, err)
			}
		}
		return validate(tx)
	})
	if err != nil {
		return fmt.Errorf("schema upgrade failed (backup %s is intact): %w", backup, err)
	}
	app.Logger().Info("Upgraded gateway schema to 0.12.6", "backup", backup)
	return nil
}
