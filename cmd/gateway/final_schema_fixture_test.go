package main

import (
	"archive/zip"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbschema"
)

// v0126Fixture is the frozen 0.12.6 database: the v0.6.0-final fixture
// (v0.6.0 tag 39df68c7f2dd19c8a08cb4828ffdb577f6a45231, PocketBase v0.39.6)
// after the 0.12.6 transitional upgrade plus VACUUM. It pins the source
// schema for the v0.13.3 transition. The upgrade that produced it is gone,
// so it cannot be regenerated.
//
//go:embed testdata/v0126/v0126.fixture
var v0126Fixture []byte

const v0126FixtureSHA256 = "79adaecdb33c0c54ea4fbd5200a79bef42b88f4bf934be2633d8d7511e2a85a7"

var currentApplicationCollections = []string{"audit_logs", "display_preferences", "gateway_sessions", "item_child_counts", "media_streams", "metric_rollups", "path_policies", "playback_sessions", "route_rules", "upstream_endpoints", "upstream_sources", "user_item_data", "users"}

func TestProductionBootstrapUpgradesV0126Schema(t *testing.T) {
	seed := seededV0126App(t)
	before := fixtureFingerprint(t, seed)
	retained := retainedFixtureState(t, seed)
	if err := seed.ClearBootstrap(); err != nil {
		t.Fatalf("reset fixture database: %v", err)
	}

	app := newGatewayApp()
	t.Cleanup(func() { _ = app.ClearBootstrap() })
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("production bootstrap v0126 schema: %v", err)
	}
	if app.HasTable("playback_events") {
		t.Fatal("production bootstrap retained the obsolete playback_events table")
	}
	wantCollections := append(slices.Clone(currentApplicationCollections), "fixture_a", "fixture_b", "fixture_rollups")
	sort.Strings(wantCollections)
	assertApplicationCollectionSet(t, app, wantCollections)
	if got := retainedFixtureState(t, app); !reflect.DeepEqual(got, retained) {
		for name, want := range retained {
			if got[name] != want {
				t.Errorf("retained state changed for %s", name)
			}
		}
		t.Fatal("production bootstrap changed retained fixture state")
	}
	assertFixtureIntegrity(t, app)
	assertRestoredBackup(t, app.DataDir(), before)
	after := fixtureFingerprint(t, app)
	if err := app.ClearBootstrap(); err != nil {
		t.Fatalf("close upgraded database: %v", err)
	}
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("bootstrap upgraded database: %v", err)
	}
	if restarted := fixtureFingerprint(t, app); restarted != after {
		t.Fatal("second production bootstrap changed the upgraded database")
	}
	fixtureBackups(t, app.DataDir(), 1)
	assertUpgradeQueryPlans(t, app)
}

func TestProductionBootstrapV0126RequiresBackup(t *testing.T) {
	seed := seededV0126App(t)
	before := fixtureFingerprint(t, seed)
	if err := seed.ClearBootstrap(); err != nil {
		t.Fatal(err)
	}
	blockedDestination := filepath.Join(seed.DataDir(), "backups")
	if err := os.WriteFile(blockedDestination, []byte("fixture blocking backup storage"), 0o600); err != nil {
		t.Fatal(err)
	}
	app := newGatewayApp()
	t.Cleanup(func() { _ = app.ClearBootstrap() })
	if err := app.Bootstrap(); err == nil || !strings.Contains(err.Error(), "backup failed") {
		t.Fatalf("bootstrap with backup destination blocked = %v", err)
	}
	if got := fixtureFingerprint(t, app); got != before {
		t.Fatal("failed backup changed schema or rows")
	}
	fixtureBackups(t, app.DataDir(), 0)
}

func TestProductionBootstrapV0126RollsBackAndRetries(t *testing.T) {
	seed := seededV0126App(t)
	before := fixtureFingerprint(t, seed)
	if err := seed.ClearBootstrap(); err != nil {
		t.Fatal(err)
	}
	app := newGatewayApp()
	t.Cleanup(func() { _ = app.ClearBootstrap() })
	failure := errors.New("injected failure after applying upgraded schema")
	hook := app.OnCollectionUpdate("media_streams").BindFunc(func(e *core.CollectionEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		if e.App.HasTable("playback_events") {
			return errors.New("rollback hook ran before the table was dropped")
		}
		return failure
	})
	if err := app.Bootstrap(); !errors.Is(err, failure) {
		t.Fatalf("bootstrap with injected failure = %v", err)
	}
	if got := fixtureFingerprint(t, app); got != before {
		t.Fatal("rolled-back upgrade changed schema or rows")
	}
	assertFixtureIntegrity(t, app)
	assertRestoredBackup(t, app.DataDir(), before)
	app.OnCollectionUpdate("media_streams").Unbind(hook)
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("retry production bootstrap: %v", err)
	}
	fixtureBackups(t, app.DataDir(), 2)
}

func TestProductionBootstrapRejectsAlteredV0126SchemaWithoutWrites(t *testing.T) {
	for _, mutation := range []struct {
		name string
		sql  string
	}{
		{"partial", "DELETE FROM _collections WHERE name = 'media_streams'"},
		{"mixed", "ALTER TABLE metric_rollups DROP COLUMN overlay_fails"},
		{"generated_column", "ALTER TABLE metric_rollups ADD COLUMN total NUMBER GENERATED ALWAYS AS (requests + errors) VIRTUAL"},
		{"unexpected_index", "CREATE INDEX unexpected_v0126_index ON audit_logs (created)"},
		{"custom_cascade", "CREATE TABLE fixture_link (event TEXT REFERENCES playback_events (id) ON DELETE CASCADE); INSERT INTO fixture_link VALUES ('fixtureplayback')"},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			seed := seededV0126App(t)
			if _, err := seed.DB().NewQuery(mutation.sql).Execute(); err != nil {
				t.Fatal(err)
			}
			before := fixtureFingerprint(t, seed)
			if err := seed.ClearBootstrap(); err != nil {
				t.Fatal(err)
			}
			app := newGatewayApp()
			t.Cleanup(func() { _ = app.ClearBootstrap() })
			if err := app.Bootstrap(); !errors.Is(err, pbschema.ErrUnsupportedSchema) {
				t.Fatalf("bootstrap altered v0126 = %v", err)
			}
			if got := fixtureFingerprint(t, app); got != before {
				t.Fatal("refusing altered v0126 changed schema or rows")
			}
			fixtureBackups(t, app.DataDir(), 0)
		})
	}
}

func seededV0126App(t *testing.T) *pocketbase.PocketBase {
	t.Helper()
	t.Chdir(t.TempDir())
	if got := fixtureSHA256(v0126Fixture); got != v0126FixtureSHA256 {
		t.Fatalf("fixture sha256 = %s", got)
	}
	writeFixtureDB(t, v0126Fixture)
	app := openFixtureApp(t, "pb_data")
	previous := append(slices.Clone(currentApplicationCollections), "playback_events")
	sort.Strings(previous)
	assertApplicationCollectionSet(t, app, previous)
	seedFrozenState(t, app)
	return app
}

func openFixtureApp(t *testing.T, dir string) *pocketbase.PocketBase {
	t.Helper()
	app := pocketbase.NewWithConfig(pocketbase.Config{DefaultDataDir: dir})
	t.Cleanup(func() { _ = app.ClearBootstrap() })
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("bootstrap fixture database: %v", err)
	}
	return app
}

func fixtureBackups(t *testing.T, dataDir string, count int) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dataDir, "backups", "pre-0-13-3-schema-*.zip"))
	if err != nil || len(matches) != count {
		t.Fatalf("upgrade backups = %v, %v, want %d archives", matches, err, count)
	}
	return matches
}

func assertRestoredBackup(t *testing.T, dataDir, want string) {
	t.Helper()
	archive, err := zip.OpenReader(fixtureBackups(t, dataDir, 1)[0])
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	restored := t.TempDir()
	for _, name := range []string{"data.db", "auxiliary.db", "fixture-note.txt"} {
		data, err := fs.ReadFile(&archive.Reader, name)
		if err != nil {
			t.Fatalf("read %s from backup: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(restored, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(restored, "fixture-note.txt")); err != nil || string(data) != "fixture file" {
		t.Fatalf("restored fixture file = %q, %v", data, err)
	}
	app := openFixtureApp(t, restored)
	if got := fixtureFingerprint(t, app); got != want {
		t.Fatal("backup did not restore the complete pre-upgrade database")
	}
	assertFixtureIntegrity(t, app)
}

func writeFixtureDB(t *testing.T, data []byte) {
	t.Helper()
	if err := os.MkdirAll("pb_data", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("pb_data", "data.db"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func seedFrozenState(t *testing.T, app core.App) {
	t.Helper()
	first := core.NewBaseCollection("fixture_a")
	if err := app.Save(first); err != nil {
		t.Fatalf("save first extra collection: %v", err)
	}
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatal(err)
	}
	second := core.NewBaseCollection("fixture_b")
	second.Fields.Add(&core.RelationField{Name: "first", CollectionId: first.Id, Required: true, MaxSelect: 1})
	second.Fields.Add(&core.RelationField{Name: "gateway_user", CollectionId: users.Id, Required: true, MaxSelect: 1})
	second.AddIndex("idx_fixture_b_first_user", true, "first, gateway_user", "")
	if err := app.Save(second); err != nil {
		t.Fatalf("save related extra collection: %v", err)
	}
	if _, err := app.DB().NewQuery("CREATE TABLE fixture_raw (id TEXT PRIMARY KEY, value TEXT NOT NULL)").Execute(); err != nil {
		t.Fatalf("create extra table: %v", err)
	}
	if _, err := app.DB().NewQuery("INSERT INTO fixture_raw (id, value) VALUES ('raw-row', 'retained')").Execute(); err != nil {
		t.Fatalf("seed extra table: %v", err)
	}
	view := core.NewViewCollection("fixture_rollups")
	view.ViewQuery = "SELECT id, requests FROM metric_rollups"
	if err := app.Save(view); err != nil {
		t.Fatalf("save extra view collection: %v", err)
	}
	app.Settings().Meta.AppName = "Fixture Gateway"
	if err := app.Save(app.Settings()); err != nil {
		t.Fatalf("save fixture settings: %v", err)
	}
	if err := os.WriteFile(filepath.Join(app.DataDir(), "fixture-note.txt"), []byte("fixture file"), 0o600); err != nil {
		t.Fatal(err)
	}

	start := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	user := fixtureRecord(t, app, "users", map[string]any{"id": "fixtureuser0001", "username": "fixture-user", "email": "fixture@example.test", "synthetic_user_id": "fixture-user", "enabled": true})
	user.SetPassword("fixture-password")
	saveFixtureRecord(t, app, user)
	saveFixtureRecord(t, app, fixtureRecord(t, app, "fixture_a", map[string]any{"id": "fixturefirst001"}))
	firstRecord, err := app.FindRecordById("fixture_a", "fixturefirst001")
	if err != nil {
		t.Fatal(err)
	}
	saveFixtureRecord(t, app, fixtureRecord(t, app, "fixture_b", map[string]any{"id": "fixturesecond01", "first": firstRecord.Id, "gateway_user": user.Id}))
	source := fixtureRecord(t, app, "upstream_sources", map[string]any{
		"id": "fixturesource01", "key": "default", "server_id": "fixture-server", "backend_username": "backend", "backend_password": "secret",
		"backend_user_agent": "fixture-agent", "backend_authorization_client": "fixture-client", "backend_authorization_device": "fixture-device", "backend_authorization_device_id": "fixture-device-id", "backend_authorization_version": "1",
	})
	saveFixtureRecord(t, app, source)
	saveFixtureRecord(t, app, fixtureRecord(t, app, "upstream_endpoints", map[string]any{"id": "fixtureendpoint", "source": source.Id, "key": "primary", "base_url": "https://fixture.example", "enabled": true, "is_default": true}))
	saveFixtureRecord(t, app, fixtureRecord(t, app, "user_item_data", map[string]any{"id": "fixtureitemdata", "gateway_user": user.Id, "synthetic_user_id": "fixture-user", "item_id": "fixture-item", "item_name": "Fixture Item"}))
	saveFixtureRecord(t, app, fixtureRecord(t, app, "playback_events", map[string]any{"id": "fixtureplayback", "gateway_user": user.Id, "item_id": "fixture-item", "event": "progress", "occurred_at": start}))
	saveFixtureRecord(t, app, fixtureRecord(t, app, "display_preferences", map[string]any{"id": "fixturedisplay1", "gateway_user": user.Id, "preference_id": "home", "client": "fixture", "payload_json": "{}"}))
	saveFixtureRecord(t, app, fixtureRecord(t, app, "audit_logs", map[string]any{"id": "fixtureauditlog", "gateway_user": user.Id, "event": "fixture"}))
	saveFixtureRecord(t, app, fixtureRecord(t, app, "gateway_sessions", map[string]any{"id": "fixturesession1", "gateway_token_hash": "fixture-token", "gateway_user": user.Id, "synthetic_user_id": "fixture-user", "expires_at": time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}))
	saveFixtureRecord(t, app, fixtureRecord(t, app, "item_child_counts", map[string]any{"id": "fixturecache001", "item_id": "fixture-item", "child_count": 3}))
	saveFixtureRecord(t, app, fixtureRecord(t, app, "metric_rollups", map[string]any{
		"id": "fixturerollup01", "resolution": "1m", "bucket": start, "boot_id": "fixture-boot", "samples": 1, "requests": 42, "userdata_fails": 3, "overlay_fails": 2,
	}))
	saveFixtureRecord(t, app, fixtureRecord(t, app, "metric_rollups", map[string]any{
		"id": "fixturehour0001", "resolution": "1h", "bucket": start.Truncate(time.Hour), "samples": 5, "requests": 210, "bytes_out": 1234,
	}))
	saveFixtureRecord(t, app, fixtureRecord(t, app, "playback_sessions", map[string]any{
		"id": "fixturewatch001", "key": "fixture-playback", "user_id": user.Id, "item_id": "fixture-item", "started_at": start, "last_seen_at": start.Add(time.Minute), "position_ticks": 600000000,
	}))
	saveFixtureRecord(t, app, fixtureRecord(t, app, "media_streams", map[string]any{
		"id": "fixturestream01", "boot_id": "fixture-boot", "stream_id": "fixture-stream", "user_id": user.Id, "item_id": "fixture-item", "completed_at": start.Add(time.Minute), "outcome": "upstream_error", "bytes_written": 800,
	}))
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

func retainedFixtureState(t *testing.T, app core.App) map[string]string {
	t.Helper()
	collections, err := app.FindAllCollections()
	if err != nil {
		t.Fatal(err)
	}
	state := make(map[string]string)
	tables := []string{"_params", "_migrations", "fixture_raw"}
	for _, collection := range collections {
		if collection.Name == "playback_events" {
			continue
		}
		if collection.Name == "metric_rollups" {
			collection.Fields.RemoveByName("userdata_fails")
			collection.Fields.RemoveByName("overlay_fails")
		}
		if strings.HasPrefix(collection.Name, "fixture_") {
			encoded, err := json.Marshal(collection)
			if err != nil {
				t.Fatal(err)
			}
			state["collection "+collection.Name] = string(encoded)
		} else {
			state["collection "+collection.Name] = collection.Id + " " + collection.Fields.String()
		}
		tables = append(tables, collection.Name)
	}
	for _, table := range tables {
		columns, err := app.TableInfo(table)
		if err != nil {
			t.Fatal(err)
		}
		if table == "metric_rollups" {
			columns = slices.DeleteFunc(columns, func(column *core.TableInfoRow) bool {
				return column.Name == "userdata_fails" || column.Name == "overlay_fails"
			})
		}
		state[table] = rawTableRows(t, app, table, columns)
	}
	return state
}

func assertUpgradeQueryPlans(t *testing.T, app core.App) {
	t.Helper()
	const sequence = "WITH RECURSIVE rows(n) AS (VALUES (1) UNION ALL SELECT n+1 FROM rows WHERE n < 2048) "
	for _, query := range []string{
		sequence + `INSERT INTO audit_logs (id, event, created)
			SELECT printf('plan%011d', n), 'fixture', strftime('%Y-%m-%d %H:%M:%fZ', '2025-12-31 23:59:55', '+' || n || ' seconds') FROM rows`,
		sequence + `INSERT INTO gateway_sessions (id, gateway_token_hash, gateway_user, expires_at, revoked_at, created)
			SELECT printf('plan%011d', n), printf('fixture-session-%d', n), 'fixtureuser0001',
			strftime('%Y-%m-%d %H:%M:%fZ', '2025-12-31 23:59:55', '+' || n || ' seconds'),
			CASE WHEN n % 500 = 0 THEN '2025-12-31 00:00:00.000Z' ELSE '' END,
			'2025-12-30 00:00:00.000Z' FROM rows`,
		"ANALYZE audit_logs",
		"ANALYZE gateway_sessions",
	} {
		if _, err := app.DB().NewQuery(query).Execute(); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name    string
		query   string
		indexes []string
	}{
		{"audit retention", "DELETE FROM audit_logs WHERE created < '2026-01-01'", []string{"idx_audit_logs_created"}},
		{"audit page", "SELECT * FROM audit_logs WHERE created >= '2026-01-01' ORDER BY created DESC, id DESC LIMIT 26", []string{"idx_audit_logs_created"}},
		{"session retention", "DELETE FROM gateway_sessions WHERE expires_at < '2026-01-01' OR (revoked_at IS NOT NULL AND revoked_at != '' AND revoked_at < '2026-01-01')", []string{"idx_gateway_sessions_expires", "idx_gateway_sessions_revoked"}},
		{"session list", "SELECT * FROM gateway_sessions ORDER BY created DESC LIMIT 101", []string{"idx_gateway_sessions_created"}},
		{"user sessions", "SELECT * FROM gateway_sessions WHERE gateway_user = 'fixtureuser0001' ORDER BY created DESC LIMIT 101", []string{"idx_gateway_sessions_user_created"}},
		{"user favorites", "SELECT * FROM user_item_data WHERE gateway_user = 'fixtureuser0001' AND is_favorite = true ORDER BY updated DESC, id DESC LIMIT 26", []string{"idx_user_item_data_gateway_updated"}},
		{"playback page", "SELECT * FROM playback_sessions WHERE started_at >= '2026-01-01' ORDER BY started_at DESC, id DESC LIMIT 26", []string{"idx_playback_sessions_started"}},
		{"user playbacks", "SELECT * FROM playback_sessions WHERE user_id = 'fixtureuser0001' AND started_at >= '2026-01-01' ORDER BY started_at DESC, id DESC LIMIT 26", []string{"idx_playback_sessions_user"}},
		{"item playbacks", "SELECT * FROM playback_sessions WHERE item_id = 'fixture-item' AND started_at >= '2026-01-01' ORDER BY started_at DESC, id DESC LIMIT 26", []string{"idx_playback_sessions_item"}},
		{"stream page", "SELECT * FROM media_streams WHERE completed_at >= '2026-01-01' ORDER BY completed_at DESC, id DESC LIMIT 26", []string{"idx_media_streams_completed"}},
		{"user streams", "SELECT * FROM media_streams WHERE user_id = 'fixtureuser0001' AND completed_at >= '2026-01-01' ORDER BY completed_at DESC, id DESC LIMIT 26", []string{"idx_media_streams_user"}},
		{"item streams", "SELECT * FROM media_streams WHERE item_id = 'fixture-item' AND completed_at >= '2026-01-01' ORDER BY completed_at DESC, id DESC LIMIT 26", []string{"idx_media_streams_item"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var plan []struct{ Detail string }
			if err := app.DB().NewQuery("EXPLAIN QUERY PLAN " + test.query).All(&plan); err != nil {
				t.Fatal(err)
			}
			for _, step := range plan {
				if strings.Contains(step.Detail, "TEMP B-TREE") {
					t.Fatalf("query plan sorts into a temporary table: %v", plan)
				}
			}
			for _, index := range test.indexes {
				if !slices.ContainsFunc(plan, func(step struct{ Detail string }) bool { return strings.Contains(step.Detail, index) }) {
					t.Fatalf("query plan = %v, want index %s", plan, index)
				}
			}
		})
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
		"SELECT coalesce(group_concat(id || ':' || value, '\n'), '') FROM fixture_raw ORDER BY id",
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
