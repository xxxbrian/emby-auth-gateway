package pbschema

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/xxxbrian/emby-auth-gateway/internal/pathpolicy"
)

func TestEnsureFreshThenExisting(t *testing.T) {
	app := testApp(t)
	if err := Ensure(app); err != nil {
		t.Fatalf("Ensure fresh: %v", err)
	}
	for _, name := range append([]string{"users"}, requiredNames...) {
		if _, err := app.FindCollectionByNameOrId(name); err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
	}
	ids := map[string]string{}
	for _, name := range requiredNames {
		c, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = c.Id
	}
	endpoint, err := app.FindCollectionByNameOrId("upstream_endpoints")
	if err != nil {
		t.Fatal(err)
	}
	if got := endpoint.Fields.GetByName("source").(*core.RelationField).CollectionId; got != ids["upstream_sources"] {
		t.Fatalf("endpoint source id = %q, want %q", got, ids["upstream_sources"])
	}
	if err := Ensure(app); err != nil {
		t.Fatalf("Ensure existing: %v", err)
	}
	for name, id := range ids {
		c, err := app.FindCollectionByNameOrId(name)
		if err != nil || c.Id != id {
			t.Fatalf("collection %s id changed", name)
		}
	}
}

func TestEnsureFreshSeedsExactDefaultPolicies(t *testing.T) {
	app := testApp(t)
	if err := Ensure(app); err != nil {
		t.Fatal(err)
	}
	records, err := app.FindRecordsByFilter("path_policies", "", "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != len(pathpolicy.Defaults()) {
		t.Fatalf("records = %d, defaults = %d", len(records), len(pathpolicy.Defaults()))
	}
	want := map[string]pathpolicy.Policy{}
	for _, p := range pathpolicy.Defaults() {
		m, path := pathpolicy.NormalizedIdentity(p.Method, p.Path)
		want[m+"\x00"+path] = p
	}
	for _, r := range records {
		m, path := pathpolicy.NormalizedIdentity(r.GetString("method"), r.GetString("path"))
		p, ok := want[m+"\x00"+path]
		if !ok || r.GetString("action") != p.Action || r.GetString("reason") != p.Reason || r.GetInt("priority") != p.Priority || r.GetBool("enabled") != p.Enabled {
			t.Fatalf("unexpected policy record %#v", r.PublicExport())
		}
	}
}

func TestEnsureRejectsModifiedPristineUsers(t *testing.T) {
	app := testApp(t)
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatal(err)
	}
	users.Fields.Add(&core.TextField{Name: "unexpected"})
	if err := app.Save(users); err != nil {
		t.Fatal(err)
	}
	if err := Ensure(app); !errors.Is(err, ErrUnsupportedSchema) {
		t.Fatalf("Ensure error = %v, want unsupported schema", err)
	}
	if _, err := app.FindCollectionByNameOrId("gateway_sessions"); err == nil {
		t.Fatal("Ensure wrote a rejected database")
	}
}

func TestEnsureRejectsPartialSchema(t *testing.T) {
	app := testApp(t)
	if err := app.Save(base("gateway_sessions")); err != nil {
		t.Fatal(err)
	}
	if err := Ensure(app); !errors.Is(err, ErrUnsupportedSchema) {
		t.Fatalf("Ensure error = %v, want unsupported schema", err)
	}
}

func TestPartialHistorySchemaIsUnsupported(t *testing.T) {
	app := testApp(t)
	if err := Ensure(app); err != nil {
		t.Fatal(err)
	}
	deleteCollections(t, app, "media_streams")
	before := fullFingerprint(t, app)
	err := Ensure(app)
	if !errors.Is(err, ErrUnsupportedSchema) {
		t.Fatalf("partial history = %v", err)
	}
	if strings.Contains(err.Error(), "0.12.6") {
		t.Fatalf("partial history reported as a pre-0.12.6 database: %v", err)
	}
	if fullFingerprint(t, app) != before {
		t.Fatal("Ensure changed a partial history schema")
	}
}

// v0126PlaybackEvents is the write-only collection dropped in 0.13.3. Its
// definition is kept here only to build databases that predate the transition.
func v0126PlaybackEvents(userID string) *core.Collection {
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

// pre0126App builds the collection layout that predates admin history.
func pre0126App(t *testing.T) core.App {
	t.Helper()
	app := testApp(t)
	if err := Ensure(app); err != nil {
		t.Fatal(err)
	}
	seedRequiredRows(t, app)
	deleteCollections(t, app, historyNames...)
	if err := app.Save(v0126PlaybackEvents("_pb_users_auth_")); err != nil {
		t.Fatal(err)
	}
	return app
}

func TestPre0126SchemaPointsAtV0126WithoutWrites(t *testing.T) {
	app := pre0126App(t)
	before := fullFingerprint(t, app)
	err := Ensure(app)
	if !errors.Is(err, ErrUnsupportedSchema) {
		t.Fatalf("pre-0.12.6 schema = %v", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "predates 0.12.6") || !strings.Contains(msg, "if this installation ran") || !strings.Contains(msg, "start v0.12.6 once") || !strings.Contains(msg, "then v0.13.3 once") || !strings.Contains(msg, "v0.13.4") {
		t.Fatalf("pre-0.12.6 error does not explain the conditional upgrade path: %v", err)
	}
	if fullFingerprint(t, app) != before {
		t.Fatal("Ensure changed a pre-0.12.6 database")
	}
	for _, name := range historyNames {
		if _, err := app.FindCollectionByNameOrId(name); err == nil {
			t.Fatalf("Ensure created %s on a pre-0.12.6 database", name)
		}
	}
}

// pre0133App approximates the collection layout of v0.12.6 through v0.13.2:
// every current collection plus the write-only playback events table. Exact
// validation of the frozen v0126 database lives in cmd/gateway fixture tests.
func pre0133App(t *testing.T) core.App {
	t.Helper()
	app := testApp(t)
	if err := Ensure(app); err != nil {
		t.Fatal(err)
	}
	seedRequiredRows(t, app)
	if err := app.Save(v0126PlaybackEvents("_pb_users_auth_")); err != nil {
		t.Fatal(err)
	}
	return app
}

func TestPre0133SchemaPointsAtV0133WithoutWrites(t *testing.T) {
	app := pre0133App(t)
	before := fullFingerprint(t, app)
	err := Ensure(app)
	if !errors.Is(err, ErrUnsupportedSchema) {
		t.Fatalf("pre-0.13.3 schema = %v", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "predates 0.13.3") || !strings.Contains(msg, "if this installation ran") || !strings.Contains(msg, "start v0.13.3 once") || !strings.Contains(msg, "v0.13.4") {
		t.Fatalf("pre-0.13.3 error does not explain the conditional upgrade path: %v", err)
	}
	if fullFingerprint(t, app) != before {
		t.Fatal("Ensure changed a pre-0.13.3 database")
	}
	if !app.HasTable(playbackEventsName) {
		t.Fatal("Ensure removed playback events from a refused database")
	}
}

func deleteCollections(t *testing.T, app core.App, names ...string) {
	t.Helper()
	for _, name := range names {
		collection, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := app.Delete(collection); err != nil {
			t.Fatalf("delete %s: %v", name, err)
		}
	}
}

func TestA_GeneratedIDsAndRelations(t *testing.T) {
	first, second := testApp(t), testApp(t)
	for i, app := range []core.App{first, second} {
		// These were formerly hard-coded application IDs. Their occupation must
		// not affect a fresh schema because PocketBase owns new IDs.
		for n := range requiredNames {
			occupied := core.NewBaseCollection(fmt.Sprintf("occupied_%d_%d", i, n), fmt.Sprintf("pbcapp%010d", n+1))
			lock(occupied)
			if err := app.Save(occupied); err != nil {
				t.Fatal(err)
			}
		}
		if err := Ensure(app); err != nil {
			t.Fatalf("Ensure app %d: %v", i, err)
		}
	}
	for name, id := range appIDs(t, first) {
		if name != "users" && (!validApplicationID(id) || strings.HasPrefix(id, "pbcapp")) {
			t.Fatalf("%s has invalid or legacy literal id %q", name, id)
		}
	}
	before := schemaFingerprint(t, first)
	if err := Ensure(first); err != nil {
		t.Fatal(err)
	}
	if after := schemaFingerprint(t, first); after != before {
		t.Fatal("existing Ensure changed IDs, relations, or physical schema")
	}
	for _, tc := range []struct{ collection, field, target string }{
		{"gateway_sessions", "gateway_user", "upstream_sources"},
		{"audit_logs", "gateway_user", "upstream_sources"},
		{"upstream_endpoints", "source", "users"},
	} {
		t.Run(tc.collection+"_"+tc.field, func(t *testing.T) {
			app := testApp(t)
			if err := Ensure(app); err != nil {
				t.Fatal(err)
			}
			c, _ := app.FindCollectionByNameOrId(tc.collection)
			c.Fields.GetByName(tc.field).(*core.RelationField).CollectionId = appIDs(t, app)[tc.target]
			// PocketBase rejects changing a relation target through Save. Exercise
			// the validator with the malformed metadata while retaining the DB
			// fingerprint to prove validation itself performs no repair.
			snapshot, err := loadCollections(app)
			if err != nil {
				t.Fatal(err)
			}
			snapshot.byName[tc.collection], snapshot.byID[c.Id] = c, c
			before := schemaFingerprint(t, app)
			if err := validateSnapshot(app, snapshot); !errors.Is(err, ErrUnsupportedSchema) {
				t.Fatalf("validate = %v", err)
			}
			if after := schemaFingerprint(t, app); after != before {
				t.Fatal("Ensure repaired invalid relation")
			}
		})
	}
}

func TestA_ApplicationIDValidator(t *testing.T) {
	for _, id := range []string{"", "bad-id", strings.Repeat("a", 101)} {
		if validApplicationID(id) {
			t.Fatalf("accepted invalid id %q", id)
		}
	}
	if !validApplicationID("opaque_ID_123") {
		t.Fatal("rejected valid opaque id")
	}
	users := configuredUsers()
	snapshot := &collectionSnapshot{byName: map[string]*core.Collection{"users": users}, byID: map[string]*core.Collection{users.Id: users}}
	for _, name := range requiredNames {
		c := core.NewBaseCollection(name, "valid_"+name)
		lock(c)
		snapshot.byName[name], snapshot.byID[c.Id] = c, c
	}
	snapshot.byName["audit_logs"].Id = snapshot.byName["gateway_sessions"].Id
	if _, err := canonicalIDs(snapshot, users, requiredNames); !errors.Is(err, ErrUnsupportedSchema) {
		t.Fatalf("duplicate id = %v", err)
	}
}

func TestF_NoncanonicalApplicationIDsAreAccepted(t *testing.T) {
	app := testApp(t)
	users, _ := app.FindCollectionByNameOrId("users")
	configureUsers(users)
	if err := app.Save(users); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{"users": users.Id}
	for i, name := range requiredNames {
		ids[name] = fmt.Sprintf("opaque_%02d_schema", i)
	}
	for _, collection := range collections(ids) {
		collection.Id = ids[collection.Name]
		if err := app.Save(collection); err != nil {
			t.Fatalf("save %s: %v", collection.Name, err)
		}
	}
	before := schemaFingerprint(t, app)
	if err := Ensure(app); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if after := schemaFingerprint(t, app); after != before {
		t.Fatal("Ensure rewrote valid noncanonical IDs")
	}
}

func TestB_InvalidAuthSecretsRejectWithoutWrites(t *testing.T) {
	setters := []struct {
		name string
		set  func(*core.Collection, string)
	}{
		{"auth", func(c *core.Collection, v string) { c.AuthToken.Secret = v }},
		{"password_reset", func(c *core.Collection, v string) { c.PasswordResetToken.Secret = v }},
		{"email_change", func(c *core.Collection, v string) { c.EmailChangeToken.Secret = v }},
		{"verification", func(c *core.Collection, v string) { c.VerificationToken.Secret = v }},
		{"file", func(c *core.Collection, v string) { c.FileToken.Secret = v }},
	}
	for _, setter := range setters {
		for _, value := range []string{"", "short", strings.Repeat("a", 256)} {
			t.Run(setter.name, func(t *testing.T) {
				// PocketBase validates token secret bounds on Save, so malformed
				// persisted collections cannot be manufactured through its API.
				users := pristineUsers()
				setter.set(users, value)
				if validAuthSecrets(users) {
					t.Fatal("validAuthSecrets accepted malformed secret")
				}
			})
		}
	}
}

func TestB_FreshClassificationRequiresValidAuthSecrets(t *testing.T) {
	app := testApp(t)
	users, _ := app.FindCollectionByNameOrId("users")
	users.AuthToken.Secret = "short"
	snapshot, err := loadCollections(app)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.byName["users"] = users
	state, err := classify(app, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if state != unsupportedSchema {
		t.Fatalf("state = %v, want unsupported", state)
	}
	if _, err := app.FindCollectionByNameOrId("gateway_sessions"); err == nil {
		t.Fatal("classification wrote collections")
	}
}

func TestB_UsersRecordAndModificationRejectWithoutWrites(t *testing.T) {
	for _, modified := range []bool{false, true} {
		t.Run(fmt.Sprintf("modified_%t", modified), func(t *testing.T) {
			app := testApp(t)
			users, _ := app.FindCollectionByNameOrId("users")
			if modified {
				users.Fields.Add(&core.TextField{Name: "unexpected"})
				if err := app.Save(users); err != nil {
					t.Fatal(err)
				}
			} else {
				record := core.NewRecord(users)
				record.Set("email", "present@example.test")
				record.Set("password", "password123")
				record.Set("passwordConfirm", "password123")
				if err := app.Save(record); err != nil {
					t.Fatal(err)
				}
			}
			before := schemaFingerprint(t, app)
			if err := Ensure(app); !errors.Is(err, ErrUnsupportedSchema) {
				t.Fatalf("Ensure = %v", err)
			}
			if after := schemaFingerprint(t, app); after != before {
				t.Fatal("Ensure wrote rejected users state")
			}
		})
	}
}

func TestFreshUsersPhysicalAndRawDriftRejectWithoutWrites(t *testing.T) {
	for _, mutate := range []string{
		"ALTER TABLE users ADD COLUMN intruder TEXT",
		"UPDATE _collections SET options = json_set(options, '$.unknown_option', true) WHERE name = 'users'",
		"UPDATE _collections SET fields = json_set(fields, '$[0].unknown_field', true) WHERE name = 'users'",
	} {
		t.Run(mutate, func(t *testing.T) {
			app := testApp(t)
			if _, err := app.DB().NewQuery(mutate).Execute(); err != nil {
				t.Fatal(err)
			}
			before := fullFingerprint(t, app)
			err := Ensure(app)
			if !errors.Is(err, ErrUnsupportedSchema) {
				t.Fatalf("Ensure = %v", err)
			}
			if after := fullFingerprint(t, app); after != before {
				t.Fatal("Ensure repaired malformed fresh users")
			}
		})
	}
}

func TestRawMetadataUnknownKeysRejectWithoutRepair(t *testing.T) {
	for _, mutate := range []string{
		"UPDATE _collections SET options = json_set(options, '$.unknown_option', true) WHERE name = 'path_policies'",
		"UPDATE _collections SET fields = json_set(fields, '$[0].unknown_field', true) WHERE name = 'path_policies'",
	} {
		t.Run(mutate, func(t *testing.T) {
			app := testApp(t)
			if err := Ensure(app); err != nil {
				t.Fatal(err)
			}
			if _, err := app.DB().NewQuery(mutate).Execute(); err != nil {
				t.Fatal(err)
			}
			before := fullFingerprint(t, app)
			if err := Ensure(app); !errors.Is(err, ErrUnsupportedSchema) {
				t.Fatalf("Ensure = %v", err)
			}
			if after := fullFingerprint(t, app); after != before {
				t.Fatal("Ensure repaired unknown raw JSON key")
			}
		})
	}
}

func TestCollectionNameIDCollisionScope(t *testing.T) {
	t.Parallel()
	first := core.NewBaseCollection("unrelated_one", "unrelated_id")
	second := core.NewBaseCollection("unrelated_id", "another_id")
	for _, tc := range []struct {
		name        string
		collections []*core.Collection
		wantErr     error
	}{
		{"unrelated_collision", []*core.Collection{first, second}, nil},
		{"own_name", []*core.Collection{core.NewBaseCollection("gateway_sessions", "gateway_sessions")}, nil},
		{"reserved_name", []*core.Collection{core.NewBaseCollection("custom_sessions", "gateway_sessions")}, ErrUnsupportedSchema},
		{"reserved_id", []*core.Collection{second, core.NewBaseCollection("gateway_sessions", second.Name)}, ErrUnsupportedSchema},
		{"legacy_name", []*core.Collection{core.NewBaseCollection("custom_events", playbackEventsName)}, ErrUnsupportedSchema},
		{"legacy_id", []*core.Collection{second, core.NewBaseCollection(playbackEventsName, second.Name)}, ErrUnsupportedSchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := &collectionSnapshot{byName: map[string]*core.Collection{}, byID: map[string]*core.Collection{}}
			for _, collection := range tc.collections {
				snapshot.byName[collection.Name], snapshot.byID[collection.Id] = collection, collection
			}
			if err := rejectRequiredIDNameCollisions(snapshot); !errors.Is(err, tc.wantErr) {
				t.Fatalf("collision check = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestFreshIDCollisionRetriesAndRefetchesRelations(t *testing.T) {
	t.Parallel()
	app := testApp(t)
	occupied := core.NewBaseCollection("occupied", "collision_id")
	lock(occupied)
	if err := app.Save(occupied); err != nil {
		t.Fatal(err)
	}
	collisions := []string{"occupied", "collision_id", "gateway_sessions", playbackEventsName}
	allocations := 0
	generateID := func() string {
		if len(collisions) > 0 {
			id := collisions[0]
			collisions = collisions[1:]
			return id
		}
		allocations++
		return fmt.Sprintf("fresh_id_%d", allocations)
	}
	if err := initializeFreshSchema(app, generateID); err != nil {
		t.Fatal(err)
	}
	gotIDs := appIDs(t, app)
	if got := gotIDs["item_child_counts"]; got != "fresh_id_1" {
		t.Fatalf("first allocated ID = %q, want fresh_id_1", got)
	}
	endpoint, err := app.FindCollectionByNameOrId("upstream_endpoints")
	if err != nil {
		t.Fatal(err)
	}
	if got := endpoint.Fields.GetByName("source").(*core.RelationField).CollectionId; got != gotIDs["upstream_sources"] {
		t.Fatalf("source relation ID = %q, want %q", got, gotIDs["upstream_sources"])
	}
}

func TestFreshIDExhaustionRollsBackAndRetries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		collection  string
		savedBefore int
	}{
		{"path_policies", 1},
		{"gateway_sessions", 4},
	} {
		t.Run(tc.collection, func(t *testing.T) {
			app := testApp(t)
			before := fullFingerprint(t, app)
			created := 0
			app.OnCollectionCreate().BindFunc(func(event *core.CollectionEvent) error {
				if err := event.Next(); err != nil {
					return err
				}
				created++
				return nil
			})
			calls := 0
			generateID := func() string {
				calls++
				if calls > tc.savedBefore && calls <= tc.savedBefore+maxFreshIDAttempts {
					if calls%2 == 0 {
						return "invalid id"
					}
					return "fresh_id_1"
				}
				return fmt.Sprintf("fresh_id_%d", calls)
			}
			err := initializeFreshSchema(app, generateID)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("allocate collection ID for %q", tc.collection)) {
				t.Fatalf("initialize fresh schema = %v, want allocation error for %s", err, tc.collection)
			}
			if created != tc.savedBefore || calls != tc.savedBefore+maxFreshIDAttempts {
				t.Fatalf("created %d collections, made %d ID attempts before exhaustion", created, calls)
			}
			if fullFingerprint(t, app) != before {
				t.Fatal("ID allocation failure changed the pristine database")
			}
			if err := Ensure(app); err != nil {
				t.Fatalf("retry after ID allocation failure: %v", err)
			}
		})
	}
}

func TestC_ExtrasAndExistingEnsureAreWriteFree(t *testing.T) {
	app := testApp(t)
	if err := Ensure(app); err != nil {
		t.Fatal(err)
	}
	seedRequiredRows(t, app)
	extra := base("unrelated_collection")
	if err := app.Save(extra); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB().NewQuery("CREATE TABLE raw_unrelated (id TEXT PRIMARY KEY, value TEXT)").Execute(); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB().NewQuery("INSERT INTO raw_unrelated VALUES ('1', 'unchanged')").Execute(); err != nil {
		t.Fatal(err)
	}
	var saves atomic.Int32
	updateHook := app.OnCollectionUpdate().BindFunc(func(e *core.CollectionEvent) error {
		saves.Add(1)
		return e.Next()
	})
	createHook := app.OnCollectionCreate().BindFunc(func(e *core.CollectionEvent) error {
		saves.Add(1)
		return e.Next()
	})
	defer app.OnCollectionUpdate().Unbind(updateHook)
	defer app.OnCollectionCreate().Unbind(createHook)
	before := fullFingerprint(t, app)
	if err := Ensure(app); err != nil {
		t.Fatal(err)
	}
	if saves.Load() != 0 {
		t.Fatalf("existing Ensure saved %d collections", saves.Load())
	}
	if after := fullFingerprint(t, app); after != before {
		t.Fatal("existing Ensure wrote metadata, schema, indexes, or records")
	}
	var value string
	if err := app.DB().NewQuery("SELECT value FROM raw_unrelated WHERE id = '1'").Row(&value); err != nil || value != "unchanged" {
		t.Fatalf("raw table changed: %q %v", value, err)
	}
}

func TestD_PhysicalDriftRejectsWithoutWrites(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"extra_column", "ALTER TABLE gateway_sessions ADD COLUMN intruder TEXT"},
		{"missing_column", "ALTER TABLE gateway_sessions DROP COLUMN remote_ip"},
		{"extra_explicit_index", "CREATE INDEX idx_intruder ON gateway_sessions (client)"},
		{"missing_expected_index", "DROP INDEX idx_gateway_sessions_token_hash"},
		{"wrong_same_name_index", "DROP INDEX idx_gateway_sessions_token_hash; CREATE INDEX idx_gateway_sessions_token_hash ON gateway_sessions (client)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := testApp(t)
			if err := Ensure(app); err != nil {
				t.Fatal(err)
			}
			if _, err := app.DB().NewQuery(tc.sql).Execute(); err != nil {
				t.Fatal(err)
			}
			before := fullFingerprint(t, app)
			if err := Ensure(app); !errors.Is(err, ErrUnsupportedSchema) {
				t.Fatalf("Ensure = %v", err)
			}
			if after := fullFingerprint(t, app); after != before {
				t.Fatal("Ensure changed drifted physical schema")
			}
		})
	}
}

func TestD_ColumnComparatorRejectsEveryPhysicalProperty(t *testing.T) {
	want := columnSpec{typ: "TEXT", notNull: true, def: "'X'", pk: 1}
	for _, got := range []columnSpec{
		{typ: "INTEGER", notNull: true, def: "'X'", pk: 1},
		{typ: "TEXT", notNull: false, def: "'X'", pk: 1},
		{typ: "TEXT", notNull: true, def: "'Y'", pk: 1},
		{typ: "TEXT", notNull: true, def: "'X'", pk: 0},
	} {
		if columnSpecsEqual(got, want) {
			t.Fatalf("accepted %#v", got)
		}
	}
}

func TestD_RebuiltTableWrongDeclaredTypeRejectsWithoutWrites(t *testing.T) {
	app := testApp(t)
	if err := Ensure(app); err != nil {
		t.Fatal(err)
	}
	var createSQL string
	if err := app.DB().NewQuery("SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'gateway_sessions'").Row(&createSQL); err != nil {
		t.Fatal(err)
	}
	indexes, err := app.TableIndexes("gateway_sessions")
	if err != nil {
		t.Fatal(err)
	}
	changed := regexp.MustCompile("(?i)([`\"]gateway_token_hash[`\"]\\s+)TEXT").ReplaceAllString(createSQL, "${1}INTEGER")
	if changed == createSQL {
		t.Fatalf("did not locate gateway_token_hash declaration in %q", createSQL)
	}
	for _, sql := range []string{
		"ALTER TABLE gateway_sessions RENAME TO gateway_sessions_before_corruption",
		changed,
		"INSERT INTO gateway_sessions SELECT * FROM gateway_sessions_before_corruption",
		"DROP TABLE gateway_sessions_before_corruption",
	} {
		if _, err := app.DB().NewQuery(sql).Execute(); err != nil {
			t.Fatal(err)
		}
	}
	for _, sql := range indexes {
		if _, err := app.DB().NewQuery(sql).Execute(); err != nil {
			t.Fatal(err)
		}
	}
	before := fullFingerprint(t, app)
	if err := Ensure(app); !errors.Is(err, ErrUnsupportedSchema) {
		t.Fatalf("Ensure = %v", err)
	}
	if after := fullFingerprint(t, app); after != before {
		t.Fatal("Ensure changed rebuilt corrupt table")
	}
}

func TestD_RebuiltTableConstraintDriftRejectsWithoutWrites(t *testing.T) {
	for _, tc := range []struct{ name, old, new string }{
		{"not_null", "`gateway_token_hash` TEXT DEFAULT '' NOT NULL", "`gateway_token_hash` TEXT DEFAULT ''"},
		{"default", "`gateway_token_hash` TEXT DEFAULT '' NOT NULL", "`gateway_token_hash` TEXT DEFAULT 'wrong' NOT NULL"},
		{"primary_key", "`id` TEXT PRIMARY KEY DEFAULT", "`id` TEXT DEFAULT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := testApp(t)
			if err := Ensure(app); err != nil {
				t.Fatal(err)
			}
			var sql string
			if err := app.DB().NewQuery("SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'gateway_sessions'").Row(&sql); err != nil {
				t.Fatal(err)
			}
			changed := strings.Replace(sql, tc.old, tc.new, 1)
			if changed == sql {
				t.Fatalf("missing declaration %q", tc.old)
			}
			indexes, err := app.TableIndexes("gateway_sessions")
			if err != nil {
				t.Fatal(err)
			}
			for _, statement := range []string{"ALTER TABLE gateway_sessions RENAME TO gateway_sessions_before_corruption", changed, "INSERT INTO gateway_sessions SELECT * FROM gateway_sessions_before_corruption", "DROP TABLE gateway_sessions_before_corruption"} {
				if _, err := app.DB().NewQuery(statement).Execute(); err != nil {
					t.Fatal(err)
				}
			}
			for _, statement := range indexes {
				if _, err := app.DB().NewQuery(statement).Execute(); err != nil {
					t.Fatal(err)
				}
			}
			before := fullFingerprint(t, app)
			if err := Ensure(app); !errors.Is(err, ErrUnsupportedSchema) {
				t.Fatalf("Ensure = %v", err)
			}
			if after := fullFingerprint(t, app); after != before {
				t.Fatal("Ensure changed rebuilt constraint drift")
			}
		})
	}
}

func TestD_IndexNormalization(t *testing.T) {
	canonical := `CREATE UNIQUE INDEX "idx" ON "things" ( "one" , [two] ) WHERE "active" = 1`
	equivalent := " create unique index `idx` on [things] (`one`, \"two\") where [active] = 1 "
	if normalizeIndex(canonical) != normalizeIndex(equivalent) {
		t.Fatal("equivalent index spellings differ")
	}
	for _, different := range []string{
		"CREATE INDEX idx ON things (one, two) WHERE active = 1",
		"CREATE UNIQUE INDEX idx ON things (two, one) WHERE active = 1",
		"CREATE UNIQUE INDEX idx ON things (one, two) WHERE active = 0",
	} {
		if normalizeIndex(canonical) == normalizeIndex(different) {
			t.Fatalf("semantic difference normalized away: %s", different)
		}
	}
}

func TestValidateTableRecognizesEquivalentIndexIdentifierQuoting(t *testing.T) {
	t.Parallel()
	app := testApp(t)
	collection := base("things")
	collection.Fields.Add(&core.BoolField{Name: "active"})
	collection.AddIndex("idx_things_active", true, "active, id", "active = 1")
	if err := app.Save(collection); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"double_quotes", `CREATE UNIQUE INDEX "idx_things_active" ON "things" ( "active" , "id" ) WHERE "active" = 1`},
		{"brackets", "CREATE UNIQUE INDEX [idx_things_active] ON [things] ([active], [id]) WHERE [active] = 1"},
		{"bare", "CREATE UNIQUE INDEX idx_things_active ON things (active, id) WHERE active = 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collection.Indexes = []string{tc.sql}
			if err := validateTable(app, collection); err != nil {
				t.Fatalf("validate equivalent index: %v", err)
			}
		})
	}
	collection.Indexes = []string{`CREATE UNIQUE INDEX "idx_things_active" ON "things" ("active", "id") WHERE "active" = 0`}
	if err := validateTable(app, collection); !errors.Is(err, errPhysicalSchemaMismatch) {
		t.Fatalf("validate different partial index = %v, want physical schema mismatch", err)
	}
}

func TestE_MetadataPartialAndTransactionSafety(t *testing.T) {
	for _, mutate := range []struct {
		name string
		fn   func(*core.Collection)
	}{
		{"rule", func(c *core.Collection) { c.ListRule = new(string); *c.ListRule = "id != ''" }},
		{"field_option", func(c *core.Collection) { c.Fields.GetByName("reason").(*core.TextField).Max = 254 }},
		{"index_metadata", func(c *core.Collection) { c.AddIndex("idx_path_policies_wrong", false, "method", "") }},
	} {
		t.Run("metadata_"+mutate.name, func(t *testing.T) {
			app := testApp(t)
			if err := Ensure(app); err != nil {
				t.Fatal(err)
			}
			c, _ := app.FindCollectionByNameOrId("path_policies")
			mutate.fn(c)
			if err := app.Save(c); err != nil {
				t.Fatal(err)
			}
			before := fullFingerprint(t, app)
			if err := Ensure(app); !errors.Is(err, ErrUnsupportedSchema) {
				t.Fatalf("Ensure = %v", err)
			}
			if fullFingerprint(t, app) != before {
				t.Fatal("Ensure changed corrupt metadata")
			}
		})
	}
	for _, names := range [][]string{{"gateway_sessions"}, {"gateway_sessions", "audit_logs"}, {"upstream_endpoints", "path_policies"}} {
		t.Run("partial_"+strings.Join(names, "_"), func(t *testing.T) {
			app := testApp(t)
			for _, name := range names {
				if err := app.Save(base(name)); err != nil {
					t.Fatal(err)
				}
			}
			before := fullFingerprint(t, app)
			if err := Ensure(app); !errors.Is(err, ErrUnsupportedSchema) {
				t.Fatalf("Ensure = %v", err)
			}
			if fullFingerprint(t, app) != before {
				t.Fatal("Ensure changed partial schema")
			}
		})
	}
	t.Run("rollback_and_retry", func(t *testing.T) {
		app := testApp(t)
		var fired atomic.Bool
		id := app.OnCollectionCreate().BindFunc(func(e *core.CollectionEvent) error {
			if e.Collection.Name == "upstream_endpoints" {
				fired.Store(true)
				return errors.New("injected create failure")
			}
			return e.Next()
		})
		if err := Ensure(app); err == nil {
			t.Fatal("Ensure unexpectedly succeeded")
		}
		app.OnCollectionCreate().Unbind(id)
		if !fired.Load() {
			t.Fatal("create hook did not fire")
		}
		if _, err := app.FindCollectionByNameOrId("gateway_sessions"); err == nil {
			t.Fatal("rollback left collection")
		}
		users, _ := app.FindCollectionByNameOrId("users")
		if !collectionEqual(users, pristineUsers()) {
			t.Fatal("rollback changed users")
		}
		if err := Ensure(app); err != nil {
			t.Fatalf("retry: %v", err)
		}
	})
}

func TestE_ConcurrentEnsureCompletesSchema(t *testing.T) {
	app := testApp(t)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- Ensure(app) }()
	}
	wg.Wait()
	close(errs)
	successes := 0
	for err := range errs {
		if err == nil {
			successes++
		}
		if err != nil && !strings.Contains(strings.ToLower(err.Error()), "database is locked") && !strings.Contains(strings.ToLower(err.Error()), "database is busy") {
			t.Fatalf("unexpected concurrent Ensure error: %v", err)
		}
		if errors.Is(err, ErrUnsupportedSchema) {
			t.Fatalf("internal race classified unsupported: %v", err)
		}
	}
	if successes == 0 {
		t.Fatal("all concurrent Ensure calls failed")
	}
	if err := Ensure(app); err != nil {
		t.Fatalf("final Ensure: %v", err)
	}
}

func appIDs(t *testing.T, app core.App) map[string]string {
	t.Helper()
	result := map[string]string{}
	for _, name := range append([]string{"users"}, requiredNames...) {
		c, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			t.Fatal(err)
		}
		result[name] = c.Id
	}
	return result
}

func schemaFingerprint(t *testing.T, app core.App) string {
	t.Helper()
	collections, err := app.FindAllCollections()
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(collections)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// fullFingerprint deliberately includes all metadata, physical DDL and rows so
// rejected and existing schemas prove that Ensure made no observable write.
func fullFingerprint(t *testing.T, app core.App) string {
	t.Helper()
	parts := []string{schemaFingerprint(t, app)}
	var ddl string
	if err := app.DB().NewQuery("SELECT coalesce(group_concat(entry, '\n'), '') FROM (SELECT type || ':' || name || ':' || coalesce(sql, '') AS entry FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name)").Row(&ddl); err != nil {
		t.Fatal(err)
	}
	parts = append(parts, ddl)
	var rawMetadata string
	if err := app.DB().NewQuery("SELECT coalesce(group_concat(entry, '\n'), '') FROM (SELECT id || ':' || name || ':' || fields || ':' || options AS entry FROM _collections ORDER BY id)").Row(&rawMetadata); err != nil {
		t.Fatal(err)
	}
	parts = append(parts, rawMetadata)
	collections, err := app.FindAllCollections()
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(collections, func(i, j int) bool { return collections[i].Name < collections[j].Name })
	for _, collection := range collections {
		name := collection.Name
		info, err := app.TableInfo(name)
		if err != nil {
			t.Fatal(err)
		}
		indexes, err := app.TableIndexes(name)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(struct {
			Info    any
			Indexes any
		}{info, indexes})
		parts = append(parts, string(data))
		records, err := app.FindRecordsByFilter(name, "", "id", 0, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		data, _ = json.Marshal(records)
		parts = append(parts, string(data))
	}
	return strings.Join(parts, "\n---\n")
}

func seedRequiredRows(t *testing.T, app core.App) {
	t.Helper()
	for _, name := range requiredNames {
		columns, err := app.TableInfo(name)
		if err != nil {
			t.Fatal(err)
		}
		names, values := make([]string, 0, len(columns)), make([]string, 0, len(columns))
		for _, c := range columns {
			if c.NotNull && !c.DefaultValue.Valid {
				names, values = append(names, `"`+c.Name+`"`), append(values, "'seed_"+name+"_"+c.Name+"'")
			}
		}
		if len(names) == 0 {
			continue
		}
		if _, err := app.DB().NewQuery("INSERT INTO \"" + name + "\" (" + strings.Join(names, ",") + ") VALUES (" + strings.Join(values, ",") + ")").Execute(); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
}

func testApp(t *testing.T) core.App {
	t.Helper()
	app, err := tests.NewTestAppWithConfig(core.BaseAppConfig{DataDir: t.TempDir(), EncryptionEnv: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	return app
}

// Pre-0.40 PocketBase stored unset lists as null; 0.40's encoding/json/v2
// stores []. Both must validate as the same schema, while a non-empty list
// still differs.
func TestEmptyAndNullListsCompareEqual(t *testing.T) {
	stored := &core.EmailField{Name: "email", OnlyDomains: []string{}}
	canonical := &core.EmailField{Name: "email"}
	if !fieldEqual(stored, canonical) {
		t.Fatal("[] and null list options differ")
	}
	if fieldEqual(&core.EmailField{Name: "email", OnlyDomains: []string{"example.test"}}, canonical) {
		t.Fatal("non-empty list compared equal to null")
	}
	raw := map[string]any{"a": []any{}, "b": []any{map[string]any{"c": []any{}}}, "d": []any{"x"}}
	nullEmptyLists(raw)
	want := map[string]any{"a": nil, "b": []any{map[string]any{"c": nil}}, "d": []any{"x"}}
	if fmt.Sprint(raw) != fmt.Sprint(want) {
		t.Fatalf("nullEmptyLists = %v", raw)
	}
}
