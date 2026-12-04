package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbschema"
)

func TestProductionBootstrapV0126RefusesViewsOverRetiredData(t *testing.T) {
	for _, test := range []struct {
		name, setup, definition, query, want string
		pocketBase                           bool
	}{
		{
			name: "column", definition: "SELECT id, userdata_fails AS counter FROM metric_rollups",
			query: "SELECT counter FROM fixture_dependency WHERE id = 'fixturerollup01'", want: "3", pocketBase: true,
		},
		{
			name: "quoted_cast", definition: `SELECT id, CAST("overlay_fails" AS INTEGER) AS counter FROM metric_rollups`,
			query: "SELECT counter FROM fixture_dependency WHERE id = 'fixturerollup01'", want: "2", pocketBase: true,
		},
		{
			name:       "indirect_quoted_cast",
			setup:      "CREATE VIEW fixture_source AS SELECT * FROM metric_rollups",
			definition: `SELECT id, CAST("overlay_fails" AS INTEGER) AS counter FROM fixture_source`,
			query:      "SELECT counter FROM fixture_dependency WHERE id = 'fixturerollup01'", want: "2",
		},
		{
			name: "wildcard", definition: "SELECT * FROM metric_rollups",
			query: "SELECT overlay_fails FROM fixture_dependency WHERE id = 'fixturerollup01'", want: "2",
		},
		{
			name:       "natural_left_join",
			setup:      "CREATE TABLE fixture_counters (overlay_fails NUMERIC UNIQUE); INSERT INTO fixture_counters VALUES (2), (5)",
			definition: "SELECT rollup.id FROM metric_rollups AS rollup NATURAL LEFT JOIN fixture_counters",
			query:      "SELECT count(*) FROM fixture_dependency WHERE id = 'fixturerollup01'", want: "1",
		},
		{
			name: "natural_join", setup: "CREATE TABLE fixture_counters (overlay_fails NUMERIC); INSERT INTO fixture_counters VALUES (2)",
			definition: "SELECT count(*) AS total FROM metric_rollups NATURAL JOIN fixture_counters",
			query:      "SELECT total FROM fixture_dependency", want: "1",
		},
		{
			name: "natural_wildcard_subquery",
			setup: `INSERT INTO metric_rollups (id, bucket, resolution, boot_id, samples, requests, overlay_fails, userdata_fails)
				SELECT 'fixtureother001', 'other', resolution, boot_id, samples, requests, 5, userdata_fails
				FROM metric_rollups WHERE id = 'fixturerollup01'`,
			definition: `SELECT rollup.requests
				FROM metric_rollups AS rollup
				NATURAL JOIN (
					SELECT 'fixturerollup01' AS id,
						(SELECT bucket FROM metric_rollups WHERE id = 'fixturerollup01') AS bucket,
						other.*
					FROM metric_rollups AS other WHERE other.id = 'fixtureother001'
				)
				WHERE rollup.id = 'fixturerollup01'`,
			query: "SELECT count(*) FROM fixture_dependency", want: "0",
		},
		{
			name: "playback_table", definition: "SELECT id, item_id FROM playback_events",
			query: "SELECT item_id FROM fixture_dependency WHERE id = 'fixtureplayback'", want: "fixture-item", pocketBase: true,
		},
		{
			name: "playback_count", definition: "SELECT count(*) AS total FROM [playback_events]",
			query: "SELECT total FROM fixture_dependency", want: "1",
		},
		{
			name:       "playback_indirect",
			setup:      "CREATE VIEW fixture_source AS SELECT [item_id] FROM [playback_events]",
			definition: "SELECT count(*) AS total FROM fixture_source",
			query:      "SELECT total FROM fixture_dependency", want: "1",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			seed := seededV0126App(t)
			if test.setup != "" {
				if _, err := seed.DB().NewQuery(test.setup).Execute(); err != nil {
					t.Fatal(err)
				}
			}
			const name = "fixture_dependency"
			if test.pocketBase {
				view := core.NewViewCollection(name)
				view.ViewQuery = test.definition
				if err := seed.Save(view); err != nil {
					t.Fatal(err)
				}
			} else if _, err := seed.DB().NewQuery("CREATE VIEW " + name + " AS " + test.definition).Execute(); err != nil {
				t.Fatal(err)
			}
			assertViewResult(t, seed, test.query, test.want)
			app := assertV0126PreflightRefusal(t, seed, name)
			assertViewResult(t, app, test.query, test.want)
		})
	}
}

func TestProductionBootstrapV0126RefusesNoncanonicalTableConstraints(t *testing.T) {
	for _, test := range []struct{ name, table, constraint string }{
		{"audit_check", "audit_logs", ", CHECK (event <> 'fixture-no-write')"},
		{"audit_unique", "audit_logs", ", UNIQUE (event)"},
		{"rollup_check", "metric_rollups", ", CHECK (requests >= 0)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			seed := seededV0126App(t)
			rebuildV0126Table(t, seed, test.table, func(ddl string) string {
				return strings.TrimSuffix(ddl, ")") + test.constraint + ")"
			})
			assertV0126PreflightRefusal(t, seed, test.table)
		})
	}
}

func TestProductionBootstrapV0126AcceptsEquivalentQuotingAndCompatibleViews(t *testing.T) {
	seed := seededV0126App(t)
	rebuildV0126Table(t, seed, "audit_logs", func(ddl string) string {
		return strings.NewReplacer("`audit_logs`", "[audit_logs]", "`event`", `"event"`, "`created`", "created").Replace(ddl)
	})
	if _, err := seed.NonconcurrentDB().(*dbx.DB).DB().Exec(`CREATE VIEW "fixture_compatible_{:view}" AS
		WITH playback_events AS (SELECT 7 AS overlay_fails)
		SELECT rollup.requests + counter.overlay_fails AS total, "userdata_fails literal" AS label
		FROM metric_rollups AS rollup CROSS JOIN playback_events AS counter
		WHERE rollup.id = 'fixturerollup01'`); err != nil {
		t.Fatal(err)
	}
	assertCompatibleView := func(app core.App) {
		t.Helper()
		var total, label string
		err := app.NonconcurrentDB().(*dbx.DB).DB().QueryRow(`SELECT total, label FROM "fixture_compatible_{:view}"`).Scan(&total, &label)
		if err != nil || total != "49" || label != "userdata_fails literal" {
			t.Errorf("compatible view returned %q, %q, %v", total, label, err)
		}
	}
	assertCompatibleView(seed)
	if err := seed.ClearBootstrap(); err != nil {
		t.Fatal(err)
	}
	app := newGatewayApp()
	t.Cleanup(func() { _ = app.ClearBootstrap() })
	if err := app.Bootstrap(); err != nil {
		t.Fatalf("bootstrap compatible v0126 = %v", err)
	}
	assertCompatibleView(app)
	fixtureBackups(t, app.DataDir(), 1)
}

func TestProductionBootstrapV0126AcceptsCompatibleViewQueries(t *testing.T) {
	for _, test := range []struct{ name, setup, definition string }{
		{
			name:  "sqlite_stat1",
			setup: "ANALYZE metric_rollups",
			definition: `SELECT requests FROM metric_rollups WHERE id = 'fixturerollup01'
				AND EXISTS (SELECT 1 FROM sqlite_stat1 WHERE tbl = 'metric_rollups')`,
		},
		{
			name:  "sqlite_stat4",
			setup: "ANALYZE metric_rollups",
			definition: `SELECT requests FROM metric_rollups WHERE id = 'fixturerollup01'
				AND (SELECT count(*) FROM sqlite_stat4) >= 0`,
		},
		{
			name:  "sqlite_sequence",
			setup: "CREATE TABLE fixture_sequence (id INTEGER PRIMARY KEY AUTOINCREMENT); DROP TABLE fixture_sequence",
			definition: `SELECT requests FROM metric_rollups WHERE id = 'fixturerollup01'
				AND NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name = 'fixture_sequence')`,
		},
		{
			name:       "natural_retained_keys",
			setup:      "CREATE TABLE fixture_keys (id TEXT PRIMARY KEY COLLATE RTRIM); INSERT INTO fixture_keys VALUES ('fixturerollup01')",
			definition: "SELECT requests FROM fixture_keys NATURAL JOIN metric_rollups",
		},
		{
			name: "retained_wildcard_subquery",
			definition: `WITH sample AS MATERIALIZED (SELECT * FROM metric_rollups WHERE id = 'fixturerollup01')
				SELECT requests FROM sample`,
		},
		{
			name: "natural_retained_wildcard_subquery",
			definition: `SELECT rollup.requests FROM metric_rollups AS rollup
				NATURAL JOIN (SELECT id, requests FROM (SELECT * FROM metric_rollups WHERE id = 'fixturerollup01' LIMIT 1))`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			seed := seededV0126App(t)
			if test.setup != "" {
				if _, err := seed.DB().NewQuery(test.setup).Execute(); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := seed.DB().NewQuery("CREATE VIEW fixture_compatible AS " + test.definition).Execute(); err != nil {
				t.Fatal(err)
			}
			const query = "SELECT requests FROM fixture_compatible"
			assertViewResult(t, seed, query, "42")
			if err := seed.ClearBootstrap(); err != nil {
				t.Fatal(err)
			}
			app := newGatewayApp()
			t.Cleanup(func() { _ = app.ClearBootstrap() })
			if err := app.Bootstrap(); err != nil {
				t.Fatalf("bootstrap compatible v0126 = %v", err)
			}
			assertViewResult(t, app, query, "42")
			fixtureBackups(t, app.DataDir(), 1)
		})
	}
}

func assertViewResult(t *testing.T, app core.App, query, want string) {
	t.Helper()
	var got string
	if err := app.DB().NewQuery(query).Row(&got); err != nil || got != want {
		t.Errorf("%s = %q, %v, want %q", query, got, err, want)
	}
}

func rebuildV0126Table(t *testing.T, app core.App, name string, change func(string) string) {
	t.Helper()
	var ddl string
	if err := app.DB().NewQuery("SELECT sql FROM sqlite_schema WHERE name = {:name}").Bind(dbx.Params{"name": name}).Row(&ddl); err != nil {
		t.Fatal(err)
	}
	changed := change(ddl)
	if changed == ddl {
		t.Fatalf("%s DDL did not change: %s", name, ddl)
	}
	indexes, err := app.TableIndexes(name)
	if err != nil {
		t.Fatal(err)
	}
	const old = "fixture_old_table"
	if _, err := app.DB().NewQuery("PRAGMA legacy_alter_table = ON").Execute(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := app.DB().NewQuery("PRAGMA legacy_alter_table = OFF").Execute(); err != nil {
			t.Error(err)
		}
	}()
	for _, statement := range []string{
		"ALTER TABLE " + quoteIdentifier(name) + " RENAME TO " + old,
		changed,
		"INSERT INTO " + quoteIdentifier(name) + " SELECT * FROM " + old,
		"DROP TABLE " + old,
	} {
		if _, err := app.DB().NewQuery(statement).Execute(); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	for _, statement := range indexes {
		if _, err := app.DB().NewQuery(statement).Execute(); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

func assertV0126PreflightRefusal(t *testing.T, seed *pocketbase.PocketBase, object string) *pocketbase.PocketBase {
	t.Helper()
	before := fixtureFingerprint(t, seed)
	if err := seed.ClearBootstrap(); err != nil {
		t.Fatal(err)
	}
	dataPath := filepath.Join(seed.DataDir(), "data.db")
	databaseHash := func() string {
		data, err := os.ReadFile(dataPath)
		if err != nil {
			t.Fatal(err)
		}
		return fixtureSHA256(data)
	}
	beforeHash := databaseHash()
	app := newGatewayApp()
	t.Cleanup(func() {
		if err := app.ClearBootstrap(); err != nil {
			t.Fatal(err)
		}
		if got := databaseHash(); got != beforeHash {
			t.Error("refusing schema upgrade changed data.db bytes")
		}
	})
	if err := app.Bootstrap(); !errors.Is(err, pbschema.ErrUnsupportedSchema) || !strings.Contains(err.Error(), object) {
		t.Errorf("bootstrap = %v, want unsupported schema naming %q", err, object)
	}
	if got := fixtureFingerprint(t, app); got != before {
		t.Error("refusing schema upgrade changed schema or rows")
	}
	t.Cleanup(func() { fixtureBackups(t, app.DataDir(), 0) })
	return app
}
