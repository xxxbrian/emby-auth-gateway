package main

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbschema"
)

// v0126Fixture is the frozen 0.12.6 database: the v0.6.0-final fixture
// (v0.6.0 tag 39df68c7f2dd19c8a08cb4828ffdb577f6a45231, PocketBase v0.39.6)
// after the 0.12.6 transitional upgrade plus VACUUM. It was the source schema
// of the v0.13.3 transition and stays pinned byte for byte: it is the exact
// database shape v0.13.4 must refuse, and it can no longer be regenerated.
//
//go:embed testdata/v0126/v0126.fixture
var v0126Fixture []byte

const v0126FixtureSHA256 = "79adaecdb33c0c54ea4fbd5200a79bef42b88f4bf934be2633d8d7511e2a85a7"

// v0133Fixture is the frozen 0.13.3 database: a copy of the v0126 fixture
// after the production bootstrap at the v0.13.3 tag
// (c5a7a2153fe861244c020ce7e3d464f4ce9c447c) upgraded it in its single
// transaction, plus VACUUM. It pins the current schema for exact validation
// and is the previous pinned fixture for the next transitional release. The
// upgrade that produced it is gone, so it cannot be regenerated.
//
//go:embed testdata/v0133/v0133.fixture
var v0133Fixture []byte

const v0133FixtureSHA256 = "a6f40041d661a8f2bed80c95326a3fa276a194e20567d66bf6a774fb5d4cffac"

var currentApplicationCollections = []string{"audit_logs", "display_preferences", "gateway_sessions", "item_child_counts", "media_streams", "metric_rollups", "path_policies", "playback_sessions", "route_rules", "upstream_endpoints", "upstream_sources", "user_item_data", "users"}

// Write-free assertions cover gateway schema validation after PocketBase
// system bootstrap: the baseline data.db hash comes from a closed,
// initialized copy, because the first open of a fixture directory lets
// PocketBase create auxiliary.db and rewrite its own migration state before
// gateway validation runs.
func TestProductionBootstrapAcceptsV0133SchemaWithoutWrites(t *testing.T) {
	seed := openFixtureApp(t, v0133Fixture, v0133FixtureSHA256)
	assertApplicationCollectionSet(t, seed, currentApplicationCollections)
	before := fixtureFingerprint(t, seed)
	if err := seed.ClearBootstrap(); err != nil {
		t.Fatalf("reset fixture database: %v", err)
	}
	dataPath := filepath.Join(seed.DataDir(), "data.db")
	beforeHash := hashFileBytes(t, dataPath)

	app := newGatewayApp()
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("production bootstrap v0133 schema: %v", err)
	}
	assertApplicationCollectionSet(t, app, currentApplicationCollections)
	assertFixtureIntegrity(t, app)
	if got := fixtureFingerprint(t, app); got != before {
		t.Fatal("production bootstrap wrote to the frozen v0133 schema")
	}
	fixtureBackups(t, app.DataDir(), 0)
	after := fixtureFingerprint(t, app)
	if err := app.ClearBootstrap(); err != nil {
		t.Fatalf("close validated database: %v", err)
	}
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("repeated production bootstrap: %v", err)
	}
	if restarted := fixtureFingerprint(t, app); restarted != after {
		t.Fatal("second production bootstrap changed the validated database")
	}
	if err := app.ClearBootstrap(); err != nil {
		t.Fatalf("close production app: %v", err)
	}
	if got := hashFileBytes(t, dataPath); got != beforeHash {
		t.Fatal("accepted production bootstrap changed data.db bytes after closing")
	}
}

func TestProductionBootstrapRefusesV0126SchemaWithoutWrites(t *testing.T) {
	for _, mutation := range []struct {
		name string
		sql  string
	}{
		{"exact", ""},
		{"mixed", "ALTER TABLE metric_rollups DROP COLUMN overlay_fails"},
		{"partial", "DELETE FROM _collections WHERE name = 'media_streams'; DROP TABLE media_streams"},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			seed := openFixtureApp(t, v0126Fixture, v0126FixtureSHA256)
			if mutation.sql != "" {
				if _, err := seed.DB().NewQuery(mutation.sql).Execute(); err != nil {
					t.Fatal(err)
				}
			}
			if mutation.name == "exact" {
				previous := append(append([]string{}, currentApplicationCollections...), "playback_events")
				sort.Strings(previous)
				assertApplicationCollectionSet(t, seed, previous)
			}
			before := fixtureFingerprint(t, seed)
			if err := seed.ClearBootstrap(); err != nil {
				t.Fatalf("reset fixture database: %v", err)
			}
			dataPath := filepath.Join(seed.DataDir(), "data.db")
			beforeHash := hashFileBytes(t, dataPath)

			app := newGatewayApp()
			err := app.Bootstrap()
			if !errors.Is(err, pbschema.ErrUnsupportedSchema) {
				t.Fatalf("bootstrap v0126 = %v, want unsupported schema", err)
			}
			if mutation.name != "partial" {
				// Exact and mixed copies match the legacy marker, so the guidance
				// must be conditional on the known installed version: the mixed
				// copy fails the tagged upgrader despite matching it.
				if msg := err.Error(); !strings.Contains(msg, "if this installation ran") || !strings.Contains(msg, "start v0.13.3 once") || !strings.Contains(msg, "v0.13.4") {
					t.Fatalf("refusal does not make the v0.13.3 upgrade conditional: %v", err)
				}
			}
			if got := fixtureFingerprint(t, app); got != before {
				t.Fatal("refusing v0126 changed schema or rows")
			}
			fixtureBackups(t, app.DataDir(), 0)
			if err := app.ClearBootstrap(); err != nil {
				t.Fatalf("close refused app: %v", err)
			}
			if got := hashFileBytes(t, dataPath); got != beforeHash {
				t.Fatal("refusing v0126 changed data.db bytes after closing")
			}
		})
	}
}

// TestV0133FixtureDerivesFromTheV0126Fixture compares structural properties
// of the two pinned fixtures: identical collection identities and default
// policy rows on one side, the retired playback_events table and metric
// counters on the other. The observed v0.13.3 tagged-bootstrap upgrade that
// produced the new fixture is recorded in ADR 0006.
func TestV0133FixtureDerivesFromTheV0126Fixture(t *testing.T) {
	old := openFixtureApp(t, v0126Fixture, v0126FixtureSHA256)
	rollups, err := old.FindCollectionByNameOrId("metric_rollups")
	if err != nil {
		t.Fatal(err)
	}
	for _, counter := range []string{"userdata_fails", "overlay_fails"} {
		if rollups.Fields.GetByName(counter) == nil {
			t.Fatalf("v0126 fixture lost the retired counter %s", counter)
		}
	}
	if !old.HasTable("playback_events") {
		t.Fatal("v0126 fixture lost playback_events")
	}
	oldIDs := collectionIDs(t, old)
	oldPolicies := rawTableRows(t, old, "path_policies", tableInfo(t, old, "path_policies"))
	if err := old.ClearBootstrap(); err != nil {
		t.Fatal(err)
	}

	frozen := openFixtureApp(t, v0133Fixture, v0133FixtureSHA256)
	if frozen.HasTable("playback_events") {
		t.Fatal("v0133 fixture retains playback_events")
	}
	rollups, err = frozen.FindCollectionByNameOrId("metric_rollups")
	if err != nil {
		t.Fatal(err)
	}
	for _, counter := range []string{"userdata_fails", "overlay_fails"} {
		if rollups.Fields.GetByName(counter) != nil {
			t.Fatalf("v0133 fixture retains the retired counter %s", counter)
		}
	}
	newIDs := collectionIDs(t, frozen)
	for _, name := range currentApplicationCollections {
		if oldIDs[name] != newIDs[name] {
			t.Fatalf("collection %s id changed across the frozen upgrade: %q != %q", name, oldIDs[name], newIDs[name])
		}
	}
	if got := rawTableRows(t, frozen, "path_policies", tableInfo(t, frozen, "path_policies")); got != oldPolicies {
		t.Fatal("default policy rows changed across the frozen upgrade")
	}
	assertFixtureIntegrity(t, frozen)
}

func collectionIDs(t *testing.T, app core.App) map[string]string {
	t.Helper()
	ids := make(map[string]string)
	for _, name := range append([]string{}, currentApplicationCollections...) {
		collection, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			t.Fatalf("find %s: %v", name, err)
		}
		ids[name] = collection.Id
	}
	return ids
}

func tableInfo(t *testing.T, app core.App, table string) []*core.TableInfoRow {
	t.Helper()
	info, err := app.TableInfo(table)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func openFixtureApp(t *testing.T, fixture []byte, pin string) *pocketbase.PocketBase {
	t.Helper()
	t.Chdir(t.TempDir())
	if got := fixtureSHA256(fixture); got != pin {
		t.Fatalf("fixture sha256 = %s, want %s", got, pin)
	}
	if err := os.MkdirAll("pb_data", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("pb_data", "data.db"), fixture, 0o600); err != nil {
		t.Fatal(err)
	}
	app := pocketbase.NewWithConfig(pocketbase.Config{DefaultDataDir: "pb_data"})
	t.Cleanup(func() { _ = app.ClearBootstrap() })
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("bootstrap fixture database: %v", err)
	}
	return app
}

func fixtureBackups(t *testing.T, dataDir string, count int) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dataDir, "backups", "pre-0-13-3-schema-*.zip"))
	if err != nil || len(matches) != count {
		t.Fatalf("upgrade backups = %v, %v, want %d archives", matches, err, count)
	}
}

func fixtureRecord(t *testing.T, app core.App, collectionName string, values map[string]any) *core.Record {
	t.Helper()
	collection, err := app.FindCollectionByNameOrId(collectionName)
	if err != nil {
		t.Fatalf("find %s: %v", collectionName, err)
	}
	record := core.NewRecord(collection)
	for key, value := range values {
		record.Set(key, value)
	}
	return record
}

func saveFixtureRecord(t *testing.T, app core.App, record *core.Record) {
	t.Helper()
	if err := app.Save(record); err != nil {
		t.Fatalf("save fixture record %q: %v", record.Id, err)
	}
}

// fixtureFingerprint captures every table, row, collection definition and
// migration entry.
func fixtureFingerprint(t *testing.T, app core.App) string {
	t.Helper()
	var tableNames string
	if err := app.DB().NewQuery("SELECT coalesce(group_concat(name, ','), '') FROM (SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name)").Row(&tableNames); err != nil {
		t.Fatal(err)
	}
	parts := make([]string, 0, 32)
	for _, table := range strings.Split(tableNames, ",") {
		if table == "" {
			continue
		}
		info, err := app.TableInfo(table)
		if err != nil {
			t.Fatal(err)
		}
		indexes, err := app.TableIndexes(table)
		if err != nil {
			t.Fatal(err)
		}
		physical, err := json.Marshal(struct{ Info, Indexes any }{info, indexes})
		if err != nil {
			t.Fatal(err)
		}
		parts = append(parts, table, string(physical), rawTableRows(t, app, table, info))
	}
	for _, query := range []string{
		"SELECT coalesce(group_concat(entry, '\n'), '') FROM (SELECT id || ':' || name || ':' || fields || ':' || options AS entry FROM _collections ORDER BY id)",
		"SELECT coalesce(group_concat(entry, '\n'), '') FROM (SELECT type || ':' || name || ':' || coalesce(sql, '') AS entry FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name)",
		"SELECT coalesce(group_concat(entry, '\n'), '') FROM (SELECT file || ':' || applied AS entry FROM _migrations ORDER BY file)",
	} {
		var value string
		if err := app.DB().NewQuery(query).Row(&value); err != nil {
			t.Fatal(err)
		}
		parts = append(parts, value)
	}
	return fmt.Sprintf("%x", strings.Join(parts, "\n---\n"))
}

func rawTableRows(t *testing.T, app core.App, table string, info []*core.TableInfoRow) string {
	t.Helper()
	columns := make([]string, 0, len(info))
	order := make([]string, 0, len(info))
	for _, column := range info {
		quoted := quoteIdentifier(column.Name)
		columns = append(columns, "quote("+quoted+")")
		if column.PK > 0 {
			order = append(order, quoted)
		}
	}
	if len(order) == 0 {
		for _, column := range info {
			order = append(order, quoteIdentifier(column.Name))
		}
	}
	var rows string
	query := "SELECT coalesce(group_concat(row, char(10)), '') FROM (SELECT " + strings.Join(columns, " || '|' || ") + " AS row FROM " + quoteIdentifier(table) + " ORDER BY " + strings.Join(order, ", ") + ")"
	if err := app.DB().NewQuery(query).Row(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

func quoteIdentifier(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

func fixtureSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hashFileBytes(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return fixtureSHA256(data)
}

func assertApplicationCollectionSet(t *testing.T, app core.App, want []string) {
	t.Helper()
	collections, err := app.FindAllCollections()
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, 10)
	for _, collection := range collections {
		if !collection.System {
			got = append(got, collection.Name)
		}
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("application collections = %v, want %v", got, want)
	}
}

func assertFixtureIntegrity(t *testing.T, app core.App) {
	t.Helper()
	var integrity string
	if err := app.DB().NewQuery("PRAGMA integrity_check").Row(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("integrity_check = %q, %v", integrity, err)
	}
	var violations int
	if err := app.DB().NewQuery("SELECT count(*) FROM pragma_foreign_key_check").Row(&violations); err != nil || violations != 0 {
		t.Fatalf("foreign_key_check count = %d, %v", violations, err)
	}
}
