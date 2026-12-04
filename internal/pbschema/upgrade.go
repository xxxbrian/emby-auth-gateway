package pbschema

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

const upgradeBackupPrefix = "pre-0-13-3-schema-"

const v0126ProbeCollation = "RTRIM"

var v0126Names = append([]string{playbackEventsName}, requiredNames...)

var v0126RemovedCounters = [...]string{"userdata_fails", "overlay_fails"}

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
			for _, name := range v0126RemovedCounters {
				current.Fields.RemoveByName(name)
			}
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
	taggedRollups, err := validateV0126TableDeclarations(app, snapshot)
	if err != nil {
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
	return validateV0126Views(app, taggedRollups)
}

var v0126DDLToken = regexp.MustCompile("(?s)--[^\\n]*|/\\*.*?\\*/|'(?:''|[^'])*'|\"(?:\"\"|[^\"])*\"|`(?:``|[^`])*`|\\[[^\\]]*\\]|[[:alnum:]_]+|\\|\\||[^[:space:]]")

func validateV0126TableDeclarations(app core.App, snapshot *collectionSnapshot) (string, error) {
	var taggedRollups string
	for _, name := range append([]string{"users"}, v0126Names...) {
		var ddl, orderedColumns string
		err := app.DB().NewQuery(`SELECT sql, (SELECT group_concat(name, ',' ORDER BY cid) FROM pragma_table_xinfo({:name}))
			FROM sqlite_schema WHERE type = 'table' AND name = {:name}`).Bind(dbx.Params{"name": name}).Row(&ddl, &orderedColumns)
		if err != nil {
			return "", fmt.Errorf("read legacy table %q declaration: %w", name, err)
		}
		schema := snapshot.byName[name]
		columns := strings.Split(orderedColumns, ",")
		for i, column := range columns {
			field := schema.Fields.GetByName(column)
			if field == nil {
				return "", fmt.Errorf("%w: table %q has unexpected column %q", ErrUnsupportedSchema, name, column)
			}
			columns[i] = "`" + column + "` " + field.ColumnType(app)
		}
		canonical := "CREATE TABLE `" + name + "` (" + strings.Join(columns, ", ") + ")"
		if !equalV0126TableDDL(ddl, canonical) {
			return "", fmt.Errorf("%w: table %q differs from the canonical SQL declaration", ErrUnsupportedSchema, name)
		}
		if name == "metric_rollups" {
			taggedRollups = canonical
			for _, counter := range v0126RemovedCounters {
				declaration := "`" + counter + "` " + schema.Fields.GetByName(counter).ColumnType(app)
				taggedRollups = strings.Replace(taggedRollups, declaration, declaration+" COLLATE "+v0126ProbeCollation, 1)
			}
		}
	}
	return taggedRollups, nil
}

func equalV0126TableDDL(ddl, canonical string) bool {
	actual := v0126DDLToken.FindAllString(ddl, -1)
	actual = slices.DeleteFunc(actual, func(token string) bool {
		return strings.HasPrefix(token, "--") || strings.HasPrefix(token, "/*")
	})
	expected := v0126DDLToken.FindAllString(canonical, -1)
	if len(actual) != len(expected) {
		return false
	}
	for i, want := range expected {
		got := actual[i]
		switch want[0] {
		case '`':
			got = strings.Trim(got, "`\"[]'")
			want = strings.Trim(want, "`")
		case '\'':
			if got != want {
				return false
			}
		}
		if !strings.EqualFold(got, want) {
			return false
		}
	}
	return true
}

type v0126SQLObject struct{ Name, SQL string }

// Renaming resolves quoted references. Comparing the compiler output with
// tagged collations exposes implicit comparisons that survive both renames.
func validateV0126Views(app core.App, taggedRollups string) error {
	var views []string
	if err := app.DB().NewQuery("SELECT name FROM sqlite_schema WHERE type = 'view' ORDER BY name").Column(&views); err != nil {
		return fmt.Errorf("list legacy views: %w", err)
	}
	if len(views) == 0 {
		return nil
	}
	var definitions []v0126SQLObject
	if err := app.DB().NewQuery(`SELECT s.name, s.sql FROM sqlite_schema AS s
		LEFT JOIN pragma_table_list AS t ON t.schema = 'main' AND t.name = s.name
		WHERE s.type IN ('table', 'view', 'index') AND s.sql IS NOT NULL
		  AND (substr(s.name, 1, 7) <> 'sqlite_' OR s.name IN ('sqlite_stat1', 'sqlite_stat4', 'sqlite_sequence'))
		  AND coalesce(t.type, '') <> 'shadow'
		ORDER BY s.type <> 'table', s.type, s.rowid`).All(&definitions); err != nil {
		return fmt.Errorf("read legacy SQL schema: %w", err)
	}
	probe, err := openV0126ViewProbe(definitions, "")
	if err != nil {
		return err
	}
	defer probe.Close()
	tagged, err := openV0126ViewProbe(definitions, taggedRollups)
	if err != nil {
		return err
	}
	defer tagged.Close()

	const columnsQuery = "SELECT name FROM pragma_table_xinfo({:name}) ORDER BY cid"
	type viewSnapshot struct {
		columns []string
		program []v0126ViewInstruction
	}
	original := make(map[string]viewSnapshot, len(views))
	for _, name := range views {
		var snapshot viewSnapshot
		if err := app.DB().NewQuery(columnsQuery).Bind(dbx.Params{"name": name}).Column(&snapshot.columns); err != nil {
			return fmt.Errorf("%w: inspect legacy view %q: %w", ErrUnsupportedSchema, name, err)
		}
		snapshot.program, err = explainV0126View(probe, name)
		if err != nil {
			return err
		}
		taggedProgram, err := explainV0126View(tagged, name)
		if err != nil {
			return err
		}
		if !slices.Equal(taggedProgram, snapshot.program) {
			return fmt.Errorf("%w: custom view %q compares a retired metric_rollups column", ErrUnsupportedSchema, name)
		}
		original[name] = snapshot
	}

	marker := "_v0126_" + core.GenerateDefaultRandomId() + "_"
	for _, column := range v0126RemovedCounters {
		if _, err := probe.NewQuery("ALTER TABLE metric_rollups RENAME COLUMN " + column + " TO " + marker + column).Execute(); err != nil {
			return fmt.Errorf("%w: resolve legacy view dependencies for metric_rollups.%s: %w", ErrUnsupportedSchema, column, err)
		}
	}
	var dependent string
	if err := probe.NewQuery(`SELECT coalesce((SELECT name FROM sqlite_schema
		WHERE type = 'view' AND instr(sql, {:marker}) > 0 ORDER BY name LIMIT 1), '')`).
		Bind(dbx.Params{"marker": marker}).Row(&dependent); err != nil {
		return fmt.Errorf("read renamed legacy view definitions: %w", err)
	}
	if dependent != "" {
		return fmt.Errorf("%w: custom view %q depends on a retired metric_rollups column", ErrUnsupportedSchema, dependent)
	}
	for _, name := range views {
		program, err := explainV0126View(probe, name)
		if err != nil {
			return err
		}
		if !slices.Equal(program, original[name].program) {
			return fmt.Errorf("%w: renaming a retired metric_rollups column changes how custom view %q reads data", ErrUnsupportedSchema, name)
		}
	}

	for _, column := range v0126RemovedCounters {
		if _, err := probe.NewQuery("ALTER TABLE metric_rollups DROP COLUMN " + marker + column).Execute(); err != nil {
			return fmt.Errorf("%w: check legacy views after removing metric_rollups.%s: %w", ErrUnsupportedSchema, column, err)
		}
	}
	if _, err := probe.NewQuery("DROP TABLE playback_events").Execute(); err != nil {
		return fmt.Errorf("remove playback_events in legacy schema probe: %w", err)
	}
	for _, name := range views {
		var columns []string
		if err := probe.NewQuery(columnsQuery).Bind(dbx.Params{"name": name}).Column(&columns); err != nil {
			return fmt.Errorf("%w: custom view %q would become invalid: %w", ErrUnsupportedSchema, name, err)
		}
		if !slices.Equal(columns, original[name].columns) {
			return fmt.Errorf("%w: schema upgrade would change custom view %q projection", ErrUnsupportedSchema, name)
		}
	}
	return nil
}

func openV0126ViewProbe(definitions []v0126SQLObject, taggedRollups string) (*dbx.DB, error) {
	probe, err := dbx.Open("sqlite", "file::memory:?_defensive=1")
	if err != nil {
		return nil, fmt.Errorf("open legacy schema probe: %w", err)
	}
	probe.DB().SetMaxOpenConns(1)
	for _, definition := range definitions {
		statement := definition.SQL
		switch definition.Name {
		case "metric_rollups":
			if taggedRollups != "" {
				statement = taggedRollups
			}
		case "sqlite_stat1", "sqlite_stat4":
			statement = "ANALYZE main.sqlite_schema"
		case "sqlite_sequence":
			table := "_v0126_sequence_" + core.GenerateDefaultRandomId()
			statement = "CREATE TABLE " + table + " (id INTEGER PRIMARY KEY AUTOINCREMENT); DROP TABLE " + table
		}
		if _, err := probe.DB().Exec(statement); err != nil {
			probe.Close()
			return nil, fmt.Errorf("copy legacy database object %q into schema probe: %w", definition.Name, err)
		}
	}
	return probe, nil
}

type v0126ViewInstruction struct {
	opcode         string
	p1, p2, p3, p5 int
	collation      string
}

// Column renames keep root pages and column positions stable. Comparing
// compiled instructions exposes implicit join changes, even when SQLite
// omitted a join from the original program. Keep the collation descriptor
// used by the tagged probe and ignore the changing schema cookie.
func explainV0126View(probe *dbx.DB, name string) ([]v0126ViewInstruction, error) {
	query := `EXPLAIN SELECT * FROM main."` + strings.ReplaceAll(name, `"`, `""`) + `"`
	rows, err := probe.DB().Query(query)
	if err != nil {
		return nil, fmt.Errorf("%w: compile legacy view %q: %w", ErrUnsupportedSchema, name, err)
	}
	defer rows.Close()
	var program []v0126ViewInstruction
	for rows.Next() {
		var step v0126ViewInstruction
		var ignored any
		var operand sql.NullString
		if err := rows.Scan(&ignored, &step.opcode, &step.p1, &step.p2, &step.p3, &operand, &step.p5, &ignored); err != nil {
			return nil, fmt.Errorf("inspect compiled legacy view %q: %w", name, err)
		}
		if step.opcode == "Transaction" {
			step.p3 = 0
		}
		if strings.Contains(operand.String, v0126ProbeCollation) {
			step.collation = operand.String
		}
		program = append(program, step)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read compiled legacy view %q: %w", name, err)
	}
	return program, nil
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
