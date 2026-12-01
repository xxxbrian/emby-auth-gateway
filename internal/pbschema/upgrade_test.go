package pbschema

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

// legacyApp returns an app whose application schema is exactly v0.6.0-final:
// a fresh canonical schema with the 0.12.6 history collections removed.
func legacyApp(t *testing.T) core.App {
	t.Helper()
	app := testApp(t)
	if err := Ensure(app); err != nil {
		t.Fatal(err)
	}
	for _, name := range historyNames {
		collection, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := app.Delete(collection); err != nil {
			t.Fatalf("delete %s: %v", name, err)
		}
	}
	return app
}

func stubBackup(t *testing.T, err error) *int {
	t.Helper()
	calls := 0
	old := createUpgradeBackup
	createUpgradeBackup = func(core.App, time.Time) (string, error) {
		calls++
		return "stub.zip", err
	}
	t.Cleanup(func() { createUpgradeBackup = old })
	return &calls
}

func TestLegacySchemaUpgradesOnceWithBackupAndKeepsRows(t *testing.T) {
	app := legacyApp(t)
	before := map[string]int{}
	for _, name := range legacyNames {
		seedOne(t, app, name)
		before[name] = rowCount(t, app, name)
	}
	calls := stubBackup(t, nil)
	if err := Ensure(app); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if *calls != 1 {
		t.Fatalf("backup calls = %d", *calls)
	}
	for _, name := range historyNames {
		if _, err := app.FindCollectionByNameOrId(name); err != nil {
			t.Fatalf("missing %s after upgrade: %v", name, err)
		}
	}
	for _, name := range legacyNames {
		if got := rowCount(t, app, name); got != before[name] || got == 0 {
			t.Fatalf("%s rows = %d, want %d", name, got, before[name])
		}
	}
	if err := Ensure(app); err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	if *calls != 1 {
		t.Fatalf("existing schema must not back up again, calls = %d", *calls)
	}
}

func TestUpgradedHistoryCollectionsMatchFreshSchema(t *testing.T) {
	upgraded := legacyApp(t)
	stubBackup(t, nil)
	if err := Ensure(upgraded); err != nil {
		t.Fatal(err)
	}
	fresh := testApp(t)
	if err := Ensure(fresh); err != nil {
		t.Fatal(err)
	}
	for _, name := range historyNames {
		got, want := storedCollection(t, upgraded, name), storedCollection(t, fresh, name)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s upgraded definition differs from fresh:\n%v\n%v", name, got, want)
		}
	}
}

func TestLegacyUpgradeRefusesModifiedLegacySchemaWithoutBackup(t *testing.T) {
	app := legacyApp(t)
	audit, err := app.FindCollectionByNameOrId("audit_logs")
	if err != nil {
		t.Fatal(err)
	}
	audit.Fields.Add(&core.TextField{Name: "hand_added"})
	if err := app.Save(audit); err != nil {
		t.Fatal(err)
	}
	calls := stubBackup(t, nil)
	if err := Ensure(app); !errors.Is(err, ErrUnsupportedSchema) {
		t.Fatalf("modified legacy = %v", err)
	}
	if *calls != 0 {
		t.Fatal("backup taken for a refused upgrade")
	}
	assertNoHistory(t, app)
}

func TestLegacyUpgradeFailsClosedWhenBackupFails(t *testing.T) {
	app := legacyApp(t)
	stubBackup(t, errors.New("disk full"))
	if err := Ensure(app); err == nil {
		t.Fatal("upgrade proceeded without a backup")
	}
	assertNoHistory(t, app)
}

func TestPartialHistorySchemaIsUnsupported(t *testing.T) {
	app := testApp(t)
	if err := Ensure(app); err != nil {
		t.Fatal(err)
	}
	collection, err := app.FindCollectionByNameOrId("media_streams")
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Delete(collection); err != nil {
		t.Fatal(err)
	}
	calls := stubBackup(t, nil)
	if err := Ensure(app); !errors.Is(err, ErrUnsupportedSchema) {
		t.Fatalf("partial history = %v", err)
	}
	if *calls != 0 {
		t.Fatal("partial history must not be upgraded")
	}
}

func rowCount(t *testing.T, app core.App, name string) int {
	t.Helper()
	var count int
	if err := app.DB().NewQuery("SELECT count(*) FROM \"" + name + "\"").Row(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func assertNoHistory(t *testing.T, app core.App) {
	t.Helper()
	for _, name := range historyNames {
		if _, err := app.FindCollectionByNameOrId(name); err == nil {
			t.Fatalf("%s created by a refused upgrade", name)
		}
	}
}

func seedOne(t *testing.T, app core.App, name string) {
	t.Helper()
	before := requiredNames
	requiredNames = []string{name}
	defer func() { requiredNames = before }()
	seedRequiredRows(t, app)
	var count int
	if err := app.DB().NewQuery("SELECT count(*) FROM \"" + name + "\"").Row(&count); err != nil {
		t.Fatal(err)
	}
	if count == 0 {
		if _, err := app.DB().NewQuery("INSERT INTO \"" + name + "\" (id) VALUES ('seed_" + name + "')").Execute(); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
}

// storedCollection returns the persisted definition without generated ids.
func storedCollection(t *testing.T, app core.App, name string) map[string]any {
	t.Helper()
	var fields, options string
	if err := app.DB().NewQuery("SELECT fields, options FROM _collections WHERE name = {:name}").Bind(map[string]any{"name": name}).Row(&fields, &options); err != nil {
		t.Fatal(err)
	}
	var decodedFields []map[string]any
	if err := json.Unmarshal([]byte(fields), &decodedFields); err != nil {
		t.Fatal(err)
	}
	for _, f := range decodedFields {
		delete(f, "id")
	}
	var decodedOptions map[string]any
	if err := json.Unmarshal([]byte(options), &decodedOptions); err != nil {
		t.Fatal(err)
	}
	collection, err := app.FindCollectionByNameOrId(name)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{"fields": decodedFields, "options": decodedOptions, "indexes": []string(collection.Indexes)}
}
