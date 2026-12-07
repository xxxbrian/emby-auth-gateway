package pbstore

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/pbschema"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/types"
)

func (s *Store) SaveItemChildCount(ctx context.Context, count domain.ItemChildCount) error {
	return s.SaveItemChildCounts(ctx, []domain.ItemChildCount{count})
}

func (s *Store) SavePlaybackState(ctx context.Context, state domain.PlaybackState) error {
	_, err := s.UpdatePlaybackState(ctx, state.GatewayUserID, state.ItemID, func(current *domain.PlaybackState) {
		*current = state
		if current.UpdatedAt.IsZero() {
			current.UpdatedAt = time.Now().UTC()
		}
	})
	return err
}

func TestRevokeSessionMissingReturnsErrNotFound(t *testing.T) {
	app, err := tests.NewTestAppWithConfig(core.BaseAppConfig{
		DataDir:       t.TempDir(),
		EncryptionEnv: "test",
	})
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	defer app.Cleanup()
	if err := pbschema.Ensure(app); err != nil {
		t.Fatalf("ensure schema: %v", err)
	}

	if _, err := app.FindCollectionByNameOrId("gateway_sessions"); err != nil {
		t.Fatalf("find gateway_sessions collection: %v", err)
	}

	err = New(app).RevokeSession(context.Background(), "missing-token-hash")
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("RevokeSession error = %v, want ErrNotFound", err)
	}
}

func TestUpstreamRuntimeLoadAndAuthCAS(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	sourceCollection, err := app.FindCollectionByNameOrId("upstream_sources")
	if err != nil {
		t.Fatalf("find source collection: %v", err)
	}
	source := core.NewRecord(sourceCollection)
	for field, value := range map[string]any{
		"key": "default", "server_id": "server", "backend_username": "backend", "backend_password": "password",
		"backend_user_agent": "agent", "backend_authorization_client": "client", "backend_authorization_device": "device", "backend_authorization_device_id": "device-id", "backend_authorization_version": "1.0",
	} {
		source.Set(field, value)
	}
	if err := app.Save(source); err != nil {
		t.Fatalf("save source: %v", err)
	}
	endpointCollection, err := app.FindCollectionByNameOrId("upstream_endpoints")
	if err != nil {
		t.Fatalf("find endpoint collection: %v", err)
	}
	endpoint := core.NewRecord(endpointCollection)
	endpoint.Set("source", source.Id)
	endpoint.Set("key", "primary")
	endpoint.Set("base_url", "https://emby.example")
	endpoint.Set("enabled", true)
	endpoint.Set("is_default", true)
	if err := app.Save(endpoint); err != nil {
		t.Fatalf("save endpoint: %v", err)
	}
	inactive := core.NewRecord(endpointCollection)
	inactive.Set("source", source.Id)
	inactive.Set("key", "backup")
	inactive.Set("base_url", "https://backup.example")
	inactive.Set("enabled", false)
	inactive.Set("is_default", false)
	if err := app.Save(inactive); err != nil {
		t.Fatalf("save inactive endpoint: %v", err)
	}
	source.Set("server_name", "immutable server")
	source.Set("last_login_error", "old error")
	if err := app.Save(source); err != nil {
		t.Fatalf("update source fixture: %v", err)
	}

	runtime, err := store.LoadDefaultUpstreamRuntime(context.Background())
	defaultEP, depErr := runtime.DefaultEndpoint()
	if err != nil || runtime.Source.ID != source.Id || depErr != nil || defaultEP.ID != endpoint.Id {
		t.Fatalf("load runtime = %#v, %v", runtime, err)
	}
	at := time.Date(2026, 7, 16, 12, 0, 0, 123_456_789, time.FixedZone("offset", 3600))
	previousUpdated := source.GetDateTime("updated")
	update := domain.UpstreamAuthUpdate{SourceID: source.Id, GenerationID: "generation-1", DeviceID: "device-2", BackendUserID: "user", BackendToken: "token", AuthenticatedAt: at}
	if err := store.CompareAndSwapUpstreamAuth(context.Background(), update); err != nil {
		t.Fatalf("CAS: %v", err)
	}
	runtime, err = store.LoadDefaultUpstreamRuntime(context.Background())
	if err != nil || runtime.Source.AuthGenerationID != "generation-1" || runtime.Source.ClientIdentity.DeviceID != "device-2" || runtime.Source.TokenUpdatedAt == nil || !runtime.Source.TokenUpdatedAt.Equal(at.Truncate(time.Millisecond)) || runtime.Source.LastLoginError != "" || runtime.Source.ServerName != "immutable server" {
		t.Fatalf("updated runtime = %#v, %v", runtime, err)
	}
	var stored struct {
		TokenAt string `db:"token_updated_at"`
		LoginAt string `db:"last_login_at"`
		Updated string `db:"updated"`
	}
	err = app.DB().NewQuery("SELECT token_updated_at, last_login_at, updated FROM upstream_sources WHERE id = {:id}").
		Bind(dbx.Params{"id": source.Id}).One(&stored)
	wantAt := at.UTC().Format(types.DefaultDateLayout)
	if err != nil || stored.TokenAt != wantAt || stored.LoginAt != wantAt || stored.Updated <= previousUpdated.String() {
		t.Fatalf("stored authentication dates = %+v, %v, want auth dates %q and updated after %q", stored, err, wantAt, previousUpdated.String())
	}
	if got, err := app.FindRecordById("upstream_endpoints", inactive.Id); err != nil || got.GetString("base_url") != "https://backup.example" {
		t.Fatalf("CAS changed inactive endpoint: %#v, %v", got, err)
	}
	if err := store.CompareAndSwapUpstreamAuth(context.Background(), update); !errors.Is(err, domain.ErrUpstreamAuthConflict) {
		t.Fatalf("stale CAS error = %v", err)
	}
}

func TestUpstreamRuntimeRejectsMalformedInactiveEndpointAndForceQuery(t *testing.T) {
	for _, baseURL := range []string{"https://backup.example?", "https://backup.example?query=value"} {
		t.Run(baseURL, func(t *testing.T) {
			app := newTestApp(t)
			source := createUpstreamSource(t, app)
			createUpstreamEndpoint(t, app, source.Id, "primary", "https://emby.example", true)
			createUpstreamEndpoint(t, app, source.Id, "backup", baseURL, false)
			if _, err := New(app).LoadDefaultUpstreamRuntime(context.Background()); !errors.Is(err, domain.ErrInvalidUpstreamTopology) {
				t.Fatalf("invalid endpoint error = %v", err)
			}
		})
	}
}

func TestUpstreamAuthCASCanceledDoesNotMutate(t *testing.T) {
	app := newTestApp(t)
	source := createUpstreamSource(t, app)
	createUpstreamEndpoint(t, app, source.Id, "primary", "https://emby.example", true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := New(app).CompareAndSwapUpstreamAuth(ctx, domain.UpstreamAuthUpdate{SourceID: source.Id, GenerationID: "generation", DeviceID: "device", BackendUserID: "user", BackendToken: "token", AuthenticatedAt: time.Now()})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled CAS error = %v", err)
	}
	record, err := app.FindRecordById("upstream_sources", source.Id)
	if err != nil || record.GetString("auth_generation_id") != "" || record.GetString("backend_token") != "" {
		t.Fatalf("canceled CAS mutated source: %#v, %v", record, err)
	}
}

func TestUpstreamAuthCASZeroRowsClassifiesNotFoundTopologyAndConflict(t *testing.T) {
	t.Run("not found", func(t *testing.T) {
		app := newTestApp(t)
		err := New(app).CompareAndSwapUpstreamAuth(context.Background(), domain.UpstreamAuthUpdate{SourceID: "missing", GenerationID: "generation", DeviceID: "device", BackendUserID: "user", BackendToken: "token", AuthenticatedAt: time.Now()})
		if !errors.Is(err, domain.ErrUpstreamNotFound) {
			t.Fatalf("not found CAS error = %v", err)
		}
	})
	t.Run("topology", func(t *testing.T) {
		app := newTestApp(t)
		source := createUpstreamSource(t, app)
		err := New(app).CompareAndSwapUpstreamAuth(context.Background(), domain.UpstreamAuthUpdate{SourceID: source.Id, ExpectedGenerationID: "old", GenerationID: "generation", DeviceID: "device", BackendUserID: "user", BackendToken: "token", AuthenticatedAt: time.Now()})
		if !errors.Is(err, domain.ErrInvalidUpstreamTopology) {
			t.Fatalf("topology CAS error = %v", err)
		}
	})
	t.Run("conflict", func(t *testing.T) {
		app := newTestApp(t)
		source := createUpstreamSource(t, app)
		createUpstreamEndpoint(t, app, source.Id, "primary", "https://emby.example", true)
		err := New(app).CompareAndSwapUpstreamAuth(context.Background(), domain.UpstreamAuthUpdate{SourceID: source.Id, ExpectedGenerationID: "old", GenerationID: "generation", DeviceID: "device", BackendUserID: "user", BackendToken: "token", AuthenticatedAt: time.Now()})
		if !errors.Is(err, domain.ErrUpstreamAuthConflict) {
			t.Fatalf("conflict CAS error = %v", err)
		}
	})
}

func TestUpstreamRuntimePreContractAndManagedAuthValidation(t *testing.T) {
	app := newTestApp(t)
	source := createUpstreamSource(t, app)
	createUpstreamEndpoint(t, app, source.Id, "primary", "https://emby.example", true)
	source.Set("backend_user_id", "stale-user")
	source.Set("backend_token", "stale-token")
	if err := app.Save(source); err != nil {
		t.Fatalf("save pre-contract source: %v", err)
	}
	if _, err := New(app).LoadDefaultUpstreamRuntime(context.Background()); err != nil {
		t.Fatalf("load pre-contract source: %v", err)
	}
	source.Set("auth_generation_id", "managed")
	if err := app.Save(source); err != nil {
		t.Fatalf("save managed source: %v", err)
	}
	if _, err := New(app).LoadDefaultUpstreamRuntime(context.Background()); !errors.Is(err, domain.ErrInvalidUpstreamTopology) {
		t.Fatalf("malformed managed source error = %v", err)
	}
}

func TestUpstreamAuthCASConcurrentOneWinner(t *testing.T) {
	app := newTestApp(t)
	source := createUpstreamSource(t, app)
	createUpstreamEndpoint(t, app, source.Id, "primary", "https://emby.example", true)
	store := New(app)
	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, generation := range []string{"generation-a", "generation-b"} {
		wg.Add(1)
		go func(generation string) {
			defer wg.Done()
			<-start
			errs <- store.CompareAndSwapUpstreamAuth(context.Background(), domain.UpstreamAuthUpdate{SourceID: source.Id, GenerationID: generation, DeviceID: "device-2", BackendUserID: "user", BackendToken: "token", AuthenticatedAt: time.Now()})
		}(generation)
	}
	close(start)
	wg.Wait()
	close(errs)
	winners := 0
	for err := range errs {
		if err == nil {
			winners++
			continue
		}
		if !errors.Is(err, domain.ErrUpstreamAuthConflict) {
			t.Fatalf("concurrent CAS error = %v", err)
		}
	}
	if winners != 1 {
		t.Fatalf("concurrent CAS winners = %d, want 1", winners)
	}
	runtime, err := store.LoadDefaultUpstreamRuntime(context.Background())
	if err != nil || (runtime.Source.AuthGenerationID != "generation-a" && runtime.Source.AuthGenerationID != "generation-b") {
		t.Fatalf("unexpected post-concurrent runtime %#v, %v", runtime, err)
	}
	defaultEP, depErr := runtime.DefaultEndpoint()
	if depErr != nil || defaultEP.BaseURL != "https://emby.example" || runtime.Source.ServerID != "server" {
		t.Fatalf("unexpected post-concurrent runtime %#v, %v", runtime, err)
	}
}

func TestUpdateUpstreamServerInfo(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	source := createUpstreamSource(t, app)
	createUpstreamEndpoint(t, app, source.Id, "primary", "https://emby.example", true)
	source.Set("server_name", "old name")
	source.Set("server_version", "old version")
	source.Set("backend_token", "old-token")
	if err := app.Save(source); err != nil {
		t.Fatalf("save fixture: %v", err)
	}
	previousUpdated := source.GetDateTime("updated")
	at := time.Date(2026, 7, 16, 12, 0, 0, 123456789, time.FixedZone("offset", 3600))
	if err := store.UpdateUpstreamServerInfo(context.Background(), domain.UpstreamServerInfoUpdate{SourceID: source.Id, ServerID: "server", ServerName: "new name", CheckedAt: at}); err != nil {
		t.Fatalf("update name: %v", err)
	}
	runtime, err := store.LoadDefaultUpstreamRuntime(context.Background())
	wantCheckedAt := at.UTC().Truncate(time.Millisecond)
	if err != nil || runtime.Source.ServerName != "new name" || runtime.Source.ServerVersion != "old version" || runtime.Source.VersionCheckedAt == nil || !runtime.Source.VersionCheckedAt.Equal(wantCheckedAt) || runtime.Source.BackendToken != "old-token" {
		t.Fatalf("updated runtime = %#v, %v", runtime, err)
	}
	record, err := app.FindRecordById("upstream_sources", source.Id)
	rawCheckedAt, ok := record.GetRaw("version_checked_at").(types.DateTime)
	if err != nil || !ok || rawCheckedAt.String() != wantCheckedAt.Format(types.DefaultDateLayout) {
		t.Fatalf("canonical checked timestamp = %#v, %v", record.GetRaw("version_checked_at"), err)
	}
	if got := record.GetDateTime("updated"); got.String() <= previousUpdated.String() {
		t.Errorf("source updated = %q, want after %q", got.String(), previousUpdated.String())
	}
	if err := store.UpdateUpstreamServerInfo(context.Background(), domain.UpstreamServerInfoUpdate{SourceID: source.Id, ServerID: "server", ServerVersion: "new version", CheckedAt: at.Add(time.Hour)}); err != nil {
		t.Fatalf("update version: %v", err)
	}
	runtime, err = store.LoadDefaultUpstreamRuntime(context.Background())
	if err != nil || runtime.Source.ServerName != "new name" || runtime.Source.ServerVersion != "new version" {
		t.Fatalf("empty preserve runtime = %#v, %v", runtime, err)
	}
	if err := store.UpdateUpstreamServerInfo(context.Background(), domain.UpstreamServerInfoUpdate{SourceID: source.Id, ServerID: "server", ServerName: "new name", ServerVersion: "new version", CheckedAt: at.Add(time.Hour)}); err != nil {
		t.Fatalf("exact no-op update: %v", err)
	}
	unicodeName := strings.Repeat("界", 255)
	unicodeVersion := strings.Repeat("界", 80)
	if err := store.UpdateUpstreamServerInfo(context.Background(), domain.UpstreamServerInfoUpdate{SourceID: source.Id, ServerID: "server", ServerName: unicodeName, ServerVersion: unicodeVersion, CheckedAt: at}); err != nil {
		t.Fatalf("unicode boundary update: %v", err)
	}
	if err := store.UpdateUpstreamServerInfo(context.Background(), domain.UpstreamServerInfoUpdate{SourceID: source.Id, ServerID: "server", ServerName: unicodeName + "界", CheckedAt: at}); !errors.Is(err, domain.ErrBadRequest) {
		t.Fatalf("unicode name max+1 error = %v", err)
	}
	if err := store.UpdateUpstreamServerInfo(context.Background(), domain.UpstreamServerInfoUpdate{SourceID: source.Id, ServerID: "server", ServerVersion: unicodeVersion + "界", CheckedAt: at}); !errors.Is(err, domain.ErrBadRequest) {
		t.Fatalf("unicode version max+1 error = %v", err)
	}
}

func TestUpdateUpstreamServerInfoErrorsAndConcurrentAuth(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	source := createUpstreamSource(t, app)
	endpoint := createUpstreamEndpoint(t, app, source.Id, "primary", "https://emby.example", true)
	backup := createUpstreamEndpoint(t, app, source.Id, "backup", "https://backup.example", false)
	source.Set("server_name", "old name")
	source.Set("server_version", "old version")
	source.Set("last_login_error", "old error")
	if err := app.Save(source); err != nil {
		t.Fatalf("save concurrent fixture: %v", err)
	}
	before, err := store.LoadDefaultUpstreamRuntime(context.Background())
	if err != nil {
		t.Fatalf("load concurrent fixture: %v", err)
	}
	endpointSnapshots := map[string]upstreamEndpointSnapshot{}
	for _, record := range []*core.Record{endpoint, backup} {
		endpointSnapshots[record.Id] = upstreamEndpointSnapshot{source: record.GetString("source"), key: record.GetString("key"), baseURL: record.GetString("base_url"), active: record.GetBool("active")}
	}
	metadataAt := time.Date(2026, 7, 16, 12, 0, 0, 123456789, time.FixedZone("offset", 3600))
	authenticatedAt := time.Date(2026, 7, 16, 12, 1, 0, 987654321, time.FixedZone("offset", -3600))
	update := domain.UpstreamServerInfoUpdate{SourceID: source.Id, ServerID: "server", CheckedAt: time.Now()}
	for _, invalid := range []domain.UpstreamServerInfoUpdate{{SourceID: " source", ServerID: "server", CheckedAt: time.Now()}, {SourceID: source.Id, ServerID: " server", CheckedAt: time.Now()}, {SourceID: source.Id, ServerID: "server", ServerName: string(make([]byte, 256)), CheckedAt: time.Now()}, {SourceID: source.Id, ServerID: "server", ServerVersion: string(make([]byte, 81)), CheckedAt: time.Now()}, {SourceID: source.Id, ServerID: "server"}} {
		if err := store.UpdateUpstreamServerInfo(context.Background(), invalid); !errors.Is(err, domain.ErrBadRequest) {
			t.Fatalf("invalid update error = %v", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := store.UpdateUpstreamServerInfo(ctx, update); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled update error = %v", err)
	}
	if err := store.UpdateUpstreamServerInfo(context.Background(), domain.UpstreamServerInfoUpdate{SourceID: "missing", ServerID: "server", CheckedAt: time.Now()}); !errors.Is(err, domain.ErrUpstreamNotFound) {
		t.Fatalf("missing source error = %v", err)
	}
	if err := store.UpdateUpstreamServerInfo(context.Background(), domain.UpstreamServerInfoUpdate{SourceID: source.Id, ServerID: "other", CheckedAt: time.Now()}); !errors.Is(err, domain.ErrUpstreamServerInfoConflict) {
		t.Fatalf("namespace mismatch error = %v", err)
	}
	start := make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		<-start
		errs <- store.UpdateUpstreamServerInfo(context.Background(), domain.UpstreamServerInfoUpdate{SourceID: source.Id, ServerID: "server", ServerName: "new", ServerVersion: "1.2", CheckedAt: metadataAt})
	}()
	go func() {
		<-start
		errs <- store.CompareAndSwapUpstreamAuth(context.Background(), domain.UpstreamAuthUpdate{SourceID: source.Id, GenerationID: "generation", DeviceID: "new-device", BackendUserID: "user", BackendToken: "token", AuthenticatedAt: authenticatedAt})
	}()
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent update: %v", err)
		}
	}
	runtime, err := store.LoadDefaultUpstreamRuntime(context.Background())
	metadataCheckedAt := metadataAt.UTC().Truncate(time.Millisecond)
	authenticatedUTC := authenticatedAt.UTC().Truncate(time.Millisecond)
	want := before.Source
	want.ServerName, want.ServerVersion, want.VersionCheckedAt = "new", "1.2", &metadataCheckedAt
	want.AuthGenerationID, want.ClientIdentity.DeviceID, want.BackendUserID, want.BackendToken = "generation", "new-device", "user", "token"
	want.TokenUpdatedAt, want.LastLoginAt, want.LastLoginError = &authenticatedUTC, &authenticatedUTC, ""
	if err != nil || !reflect.DeepEqual(runtime.Source, want) {
		t.Fatalf("concurrent updates lost data: %#v, %v", runtime, err)
	}
	for id, wantEndpoint := range endpointSnapshots {
		record, err := app.FindRecordById("upstream_endpoints", id)
		if err != nil {
			t.Fatalf("find endpoint %s: %v", id, err)
		}
		gotEndpoint := upstreamEndpointSnapshot{source: record.GetString("source"), key: record.GetString("key"), baseURL: record.GetString("base_url"), active: record.GetBool("active")}
		if gotEndpoint != wantEndpoint {
			t.Fatalf("endpoint %s changed: %#v, %v", id, gotEndpoint, err)
		}
	}
	if err := app.Delete(endpoint); err != nil {
		t.Fatalf("delete endpoint: %v", err)
	}
	if err := store.UpdateUpstreamServerInfo(context.Background(), domain.UpstreamServerInfoUpdate{SourceID: source.Id, ServerID: "other", CheckedAt: time.Now()}); !errors.Is(err, domain.ErrInvalidUpstreamTopology) {
		t.Fatalf("malformed topology error = %v", err)
	}
}

type upstreamEndpointSnapshot struct {
	source  string
	key     string
	baseURL string
	active  bool
}

func TestUpdateUpstreamServerInfoMissingSchemaIsUnavailable(t *testing.T) {
	app := newTestApp(t)
	endpoints, err := app.FindCollectionByNameOrId("upstream_endpoints")
	if err != nil {
		t.Fatalf("find endpoint collection: %v", err)
	}
	if err := app.Delete(endpoints); err != nil {
		t.Fatalf("delete endpoint collection: %v", err)
	}
	collection, err := app.FindCollectionByNameOrId("upstream_sources")
	if err != nil {
		t.Fatalf("find source collection: %v", err)
	}
	if err := app.Delete(collection); err != nil {
		t.Fatalf("delete source collection: %v", err)
	}
	err = New(app).UpdateUpstreamServerInfo(context.Background(), domain.UpstreamServerInfoUpdate{SourceID: "123456789012345", ServerID: "server", CheckedAt: time.Now()})
	if !errors.Is(err, domain.ErrStoreUnavailable) {
		t.Fatalf("missing schema error = %v", err)
	}
}

func TestUpstreamRuntimeReadIsCoherentDuringTransactionUpdate(t *testing.T) {
	app := newTestApp(t)
	source := createUpstreamSource(t, app)
	source.Set("server_name", "old-server")
	if err := app.Save(source); err != nil {
		t.Fatalf("save source: %v", err)
	}
	endpoint := createUpstreamEndpoint(t, app, source.Id, "primary", "https://old.example", true)
	sourceUpdated := make(chan struct{})
	continueUpdate := make(chan struct{})
	writerErr := make(chan error, 1)
	go func() {
		writerErr <- app.RunInTransaction(func(tx core.App) error {
			txSource, err := tx.FindRecordById("upstream_sources", source.Id)
			if err != nil {
				return err
			}
			txSource.Set("server_name", "new-server")
			if err := tx.Save(txSource); err != nil {
				return err
			}
			close(sourceUpdated)
			<-continueUpdate
			txEndpoint, err := tx.FindRecordById("upstream_endpoints", endpoint.Id)
			if err != nil {
				return err
			}
			txEndpoint.Set("base_url", "https://new.example")
			return tx.Save(txEndpoint)
		})
	}()
	select {
	case <-sourceUpdated:
	case <-time.After(5 * time.Second):
		t.Fatal("writer did not update source")
	}
	loaderStarted := make(chan struct{})
	loaderResult := make(chan *domain.UpstreamRuntime, 1)
	loaderErr := make(chan error, 1)
	go func() {
		close(loaderStarted)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		runtime, err := New(app).LoadDefaultUpstreamRuntime(ctx)
		loaderResult <- runtime
		loaderErr <- err
	}()
	select {
	case <-loaderStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("loader did not start")
	}
	close(continueUpdate)
	select {
	case err := <-writerErr:
		if err != nil {
			t.Fatalf("writer transaction: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("writer transaction did not finish")
	}
	var runtime *domain.UpstreamRuntime
	var err error
	select {
	case runtime = <-loaderResult:
		err = <-loaderErr
	case <-time.After(5 * time.Second):
		t.Fatal("loader did not finish")
	}
	if err != nil {
		t.Fatalf("concurrent loader: %v", err)
	}
	old := runtime.Source.ServerName == "old-server" && defaultBaseURL(runtime) == "https://old.example"
	new := runtime.Source.ServerName == "new-server" && defaultBaseURL(runtime) == "https://new.example"
	if !old && !new {
		t.Fatalf("mixed runtime snapshot: %#v", runtime)
	}
}

func TestUpstreamRuntimeReadDoesNotWaitForWritePool(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	source := createUpstreamSource(t, app)
	createUpstreamEndpoint(t, app, source.Id, "primary", "https://emby.example", true)

	writer, err := app.NonconcurrentDB().(*dbx.DB).Begin()
	if err != nil {
		t.Fatalf("begin writer transaction: %v", err)
	}
	defer writer.Rollback()
	if _, err := writer.NewQuery("UPDATE upstream_sources SET server_name = 'uncommitted'").Execute(); err != nil {
		t.Fatalf("hold write pool: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var runtime *domain.UpstreamRuntime
	var readErr error
	done := make(chan struct{})
	go func() {
		runtime, readErr = New(app).LoadDefaultUpstreamRuntime(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		_ = writer.Rollback()
		<-done
		t.Fatalf("runtime read did not finish with the write pool held: %v", ctx.Err())
	}
	if readErr != nil {
		t.Fatalf("load upstream runtime: %v", readErr)
	}
	if runtime == nil || runtime.Source.ID != source.Id || runtime.Source.ServerName != "" || defaultBaseURL(runtime) != "https://emby.example" {
		t.Fatal("runtime read did not return the committed source and endpoint")
	}
}

// defaultBaseURL returns the default endpoint base URL of a runtime, or "".
func defaultBaseURL(runtime *domain.UpstreamRuntime) string {
	if runtime == nil {
		return ""
	}
	ep, err := runtime.DefaultEndpoint()
	if err != nil {
		return ""
	}
	return ep.BaseURL
}

func createUpstreamSource(t *testing.T, app core.App) *core.Record {
	t.Helper()
	collection, err := app.FindCollectionByNameOrId("upstream_sources")
	if err != nil {
		t.Fatalf("find source collection: %v", err)
	}
	record := core.NewRecord(collection)
	for field, value := range map[string]any{
		"key": "default", "server_id": "server", "backend_username": "backend", "backend_password": "password",
		"backend_user_agent": "agent", "backend_authorization_client": "client", "backend_authorization_device": "device", "backend_authorization_device_id": "device-id", "backend_authorization_version": "1.0",
	} {
		record.Set(field, value)
	}
	if err := app.Save(record); err != nil {
		t.Fatalf("save source: %v", err)
	}
	return record
}

func createUpstreamEndpoint(t *testing.T, app core.App, sourceID, key, baseURL string, active bool) *core.Record {
	t.Helper()
	collection, err := app.FindCollectionByNameOrId("upstream_endpoints")
	if err != nil {
		t.Fatalf("find endpoint collection: %v", err)
	}
	record := core.NewRecord(collection)
	record.Set("source", sourceID)
	record.Set("key", key)
	record.Set("base_url", baseURL)
	record.Set("enabled", active)
	record.Set("is_default", active)
	if err := app.Save(record); err != nil {
		t.Fatalf("save endpoint: %v", err)
	}
	return record
}

func TestUpstreamRuntimeMissingSchemaIsUnavailable(t *testing.T) {
	app := newTestApp(t)
	collection, err := app.FindCollectionByNameOrId("upstream_endpoints")
	if err != nil {
		t.Fatalf("find endpoint collection: %v", err)
	}
	if err := app.Delete(collection); err != nil {
		t.Fatalf("delete endpoint collection: %v", err)
	}
	if _, err := New(app).LoadDefaultUpstreamRuntime(context.Background()); !errors.Is(err, domain.ErrStoreUnavailable) {
		t.Fatalf("missing schema error = %v", err)
	}
	if err := New(app).CompareAndSwapUpstreamAuth(context.Background(), domain.UpstreamAuthUpdate{SourceID: "source", GenerationID: "generation", DeviceID: "device", BackendUserID: "user", BackendToken: "token", AuthenticatedAt: time.Now()}); !errors.Is(err, domain.ErrStoreUnavailable) {
		t.Fatalf("missing schema CAS error = %v", err)
	}
}

func TestUpdatePlaybackResolutionDoesNotClobberUserData(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	userID := createGatewayUser(t, app, "alice", "gateway-user")
	orphanedAt := time.Date(2026, 7, 17, 2, 0, 0, 0, time.UTC)

	if err := store.SavePlaybackState(context.Background(), domain.PlaybackState{
		GatewayUserID:         userID,
		SyntheticUserID:       "gateway-user",
		ItemID:                "item-1",
		ItemName:              "Old Name",
		ItemType:              "Movie",
		PlaybackPositionTicks: 999,
		Played:                true,
		IsFavorite:            true,
		HideFromResume:        true,
		PlayCount:             4,
		Fingerprint:           "type=Movie|name=Old Name",
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}
	before, err := store.FindPlaybackState(context.Background(), userID, "item-1")
	if err != nil {
		t.Fatalf("FindPlaybackState before: %v", err)
	}
	time.Sleep(25 * time.Millisecond)

	if _, err := store.UpdatePlaybackState(context.Background(), userID, "item-1", func(state *domain.PlaybackState) {
		state.ItemName = "New Name"
		state.ItemType = "Movie"
		state.SeriesID = "series-1"
		state.SeriesName = "Show"
		state.SeasonID = "season-1"
		state.IndexNumber = 2
		state.ParentIndexNumber = 1
		state.RunTimeTicks = 5000
		state.Fingerprint = "type=Movie|name=New Name"
		state.OrphanedAt = &orphanedAt
	}); err != nil {
		t.Fatalf("resolution update: %v", err)
	}

	state, err := store.FindPlaybackState(context.Background(), userID, "item-1")
	if err != nil {
		t.Fatalf("FindPlaybackState: %v", err)
	}
	if !state.IsFavorite || !state.Played || state.PlaybackPositionTicks != 999 || state.PlayCount != 4 || !state.HideFromResume {
		t.Fatalf("user data clobbered: %#v", state)
	}
	if state.ItemName != "New Name" || state.SeriesID != "series-1" || state.SeasonID != "season-1" || state.RunTimeTicks != 5000 || state.Fingerprint != "type=Movie|name=New Name" {
		t.Fatalf("metadata not updated: %#v", state)
	}
	if state.OrphanedAt == nil || !state.OrphanedAt.Equal(orphanedAt) {
		t.Fatalf("orphaned_at not updated: %#v", state.OrphanedAt)
	}
	if !state.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("UpdatedAt advanced by resolution save: before=%v after=%v", before.UpdatedAt, state.UpdatedAt)
	}
}

func TestUpdatePlaybackResolutionCreatesMissingRow(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	userID := createGatewayUser(t, app, "alice", "gateway-user")
	if _, err := store.UpdatePlaybackState(context.Background(), userID, "item-new", func(state *domain.PlaybackState) {
		state.SyntheticUserID = "gateway-user"
		state.ItemName = "Fresh"
		state.ItemType = "Movie"
		state.Fingerprint = "type=Movie|name=Fresh"
	}); err != nil {
		t.Fatalf("resolution update: %v", err)
	}
	state, err := store.FindPlaybackState(context.Background(), userID, "item-new")
	if err != nil || state.ItemName != "Fresh" || state.IsFavorite || state.Played || state.PlaybackPositionTicks != 0 {
		t.Fatalf("unexpected new state: %#v err=%v", state, err)
	}
}

func TestSetEpisodesPlayedPreservesIndependentState(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	ctx := t.Context()
	userID := createGatewayUser(t, app, "alice", "gateway-user")
	likes := false
	if err := store.SavePlaybackState(ctx, domain.PlaybackState{
		GatewayUserID: userID, SyntheticUserID: "gateway-user", ItemID: "episode", ItemType: "Episode",
		PlayCount: 5, PlaybackPositionTicks: 1200, IsFavorite: true, Likes: &likes, HideFromResume: true,
	}); err != nil {
		t.Fatal(err)
	}
	title := strings.Repeat("映", 255)
	series := strings.Repeat("画", 255)
	resolve := func(state *domain.PlaybackState) error {
		state.SyntheticUserID = "gateway-user"
		state.ItemName = title + "題"
		state.ItemType = "Episode"
		state.SeriesID = "show"
		state.SeriesName = series + "題"
		return nil
	}
	ids := []string{"episode", "new-episode"}
	check := func(played bool) *domain.PlaybackState {
		t.Helper()
		if err := store.SetEpisodesPlayed(ctx, userID, ids, played, resolve); err != nil {
			t.Fatal(err)
		}
		state, err := store.FindPlaybackState(ctx, userID, "episode")
		if err != nil {
			t.Fatal(err)
		}
		if !state.IsFavorite || state.Likes == nil || *state.Likes || !state.HideFromResume ||
			state.Played != played || state.PlayCount != 6 || state.PlaybackPositionTicks != 0 || state.SeriesID != "show" || state.LastPlayedDate == nil {
			t.Fatalf("played = %v, unexpected episode state %#v", played, state)
		}
		if (played && (state.PlayedPercentage == nil || *state.PlayedPercentage != 100)) || (!played && state.PlayedPercentage != nil) {
			t.Fatalf("played = %v, played percentage = %v", played, state.PlayedPercentage)
		}
		if state.ItemName != title || state.SeriesName != series {
			t.Fatal("episode names were not bounded")
		}
		return state
	}
	watched := check(true)
	unchanged := time.Date(2026, 7, 17, 12, 0, 0, 0, time.UTC)
	if _, err := app.DB().Update("user_item_data", dbx.Params{"updated": unchanged.Format(types.DefaultDateLayout)},
		dbx.HashExp{"gateway_user": userID, "item_id": "episode"}).Execute(); err != nil {
		t.Fatal(err)
	}
	updates := trackPersonalRowUpdates(t, app)
	if retry := check(true); !retry.UpdatedAt.Equal(unchanged) || !retry.LastPlayedDate.Equal(*watched.LastPlayedDate) {
		t.Fatalf("repeated watch changed update or watch time: %#v", retry)
	}
	if count := updates(); count != 0 {
		t.Errorf("repeated watch updated %d episode rows, want zero", count)
	}
	if unwatched := check(false); !unwatched.LastPlayedDate.Equal(*watched.LastPlayedDate) {
		t.Fatalf("unwatch changed last played date: %#v", unwatched)
	}
	cold, err := store.FindPlaybackState(ctx, userID, "new-episode")
	if err != nil || cold.Played || cold.PlayCount != 1 || cold.PlayedPercentage != nil || cold.SeriesID != "show" {
		t.Fatalf("new episode state = %#v, err = %v", cold, err)
	}
}

func TestClassifyUpstreamStoreErrorWrapsRootCause(t *testing.T) {
	root := errors.New("sql: connection refused")
	err := classifyUpstreamStoreError(context.Background(), root)
	if !errors.Is(err, domain.ErrStoreUnavailable) {
		t.Fatalf("error = %v, want ErrStoreUnavailable", err)
	}
	if !errors.Is(err, root) {
		t.Fatalf("error = %v, want root cause %v", err, root)
	}
	if got := classifyUpstreamStoreError(context.Background(), domain.ErrNotFound); !errors.Is(got, domain.ErrNotFound) || errors.Is(got, domain.ErrStoreUnavailable) {
		t.Fatalf("domain error rewritten: %v", got)
	}
}

func TestPlaybackStateIsScopedByGatewayUserAndItem(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	u1 := createGatewayUser(t, app, "alice", "gateway-user-1")
	u2 := createGatewayUser(t, app, "bob", "gateway-user-2")
	pct1 := 42.5
	pct2 := 88.25
	lastPlayed := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)

	if err := store.SavePlaybackState(context.Background(), domain.PlaybackState{GatewayUserID: u1, SyntheticUserID: "gateway-user-1", ItemID: "item-1", PlaybackPositionTicks: 6000000000, PlayedPercentage: &pct1, PlayCount: 1}); err != nil {
		t.Fatalf("save u1 playback state: %v", err)
	}
	if err := store.SavePlaybackState(context.Background(), domain.PlaybackState{GatewayUserID: u2, SyntheticUserID: "gateway-user-2", ItemID: "item-1", PlaybackPositionTicks: 8800, PlayedPercentage: &pct2, Played: true, LastPlayedDate: &lastPlayed, PlayCount: 3}); err != nil {
		t.Fatalf("save u2 playback state: %v", err)
	}

	state1, err := store.FindPlaybackState(context.Background(), u1, "item-1")
	if err != nil {
		t.Fatalf("find u1 playback state: %v", err)
	}
	state2, err := store.FindPlaybackState(context.Background(), u2, "item-1")
	if err != nil {
		t.Fatalf("find u2 playback state: %v", err)
	}
	if state1.PlaybackPositionTicks != 6000000000 || state1.Played || state1.PlayCount != 1 || state1.PlayedPercentage == nil || *state1.PlayedPercentage != pct1 {
		t.Fatalf("unexpected u1 state: %#v", state1)
	}
	if state2.PlaybackPositionTicks != 8800 || !state2.Played || state2.PlayCount != 3 || state2.PlayedPercentage == nil || *state2.PlayedPercentage != pct2 || state2.LastPlayedDate == nil {
		t.Fatalf("unexpected u2 state: %#v", state2)
	}

	played, resumable := true, true
	rewatches, err := store.ListPlaybackStates(t.Context(), u2, domain.PlaybackStateFilter{Played: &played, Resumable: &resumable})
	if err != nil || len(rewatches) != 1 || rewatches[0].ItemID != "item-1" {
		t.Fatalf("played and resumable states = %+v, err = %v, want item-1", rewatches, err)
	}

	pctUpdated := 95.0
	if err := store.SavePlaybackState(context.Background(), domain.PlaybackState{GatewayUserID: u1, SyntheticUserID: "gateway-user-1", ItemID: "item-1", PlaybackPositionTicks: 9900, PlayedPercentage: &pctUpdated, Played: true, PlayCount: 2}); err != nil {
		t.Fatalf("update u1 playback state: %v", err)
	}
	records, err := app.FindRecordsByFilter("user_item_data", "gateway_user = {:gatewayUserID} && item_id = 'item-1'", "", 0, 0, dbx.Params{"gatewayUserID": u1})
	if err != nil {
		t.Fatalf("query u1 playback states: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("u1 playback state records = %d, want 1", len(records))
	}
}

func TestPlaybackStateTicksRoundTripWithinExactRange(t *testing.T) {
	t.Parallel()

	app := newTestApp(t)
	store := New(app)
	userID := createGatewayUser(t, app, "alice", "gateway-user")
	want := domain.PlaybackState{
		GatewayUserID:         userID,
		SyntheticUserID:       "gateway-user",
		ItemID:                "movie",
		RunTimeTicks:          1<<53 - 1,
		PlaybackPositionTicks: 1<<53 - 3,
	}
	if err := store.SavePlaybackState(t.Context(), want); err != nil {
		t.Fatal(err)
	}
	got, err := store.FindPlaybackState(t.Context(), userID, want.ItemID)
	if err != nil {
		t.Fatal(err)
	}
	if got.RunTimeTicks != want.RunTimeTicks || got.PlaybackPositionTicks != want.PlaybackPositionTicks {
		t.Fatalf("runtime/position ticks = %d/%d, want %d/%d", got.RunTimeTicks, got.PlaybackPositionTicks, want.RunTimeTicks, want.PlaybackPositionTicks)
	}
}

func TestUserItemDataFieldsAndDisplayPreferencesArePersisted(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	userID := createGatewayUser(t, app, "alice", "gateway-user")
	likes := true
	lastSeen := time.Date(2026, 7, 8, 13, 0, 0, 0, time.UTC)

	if err := store.SavePlaybackState(context.Background(), domain.PlaybackState{
		GatewayUserID:         userID,
		SyntheticUserID:       "gateway-user",
		ItemID:                "episode-1",
		ItemName:              "Episode 1",
		ItemType:              "Episode",
		SeriesID:              "series-1",
		SeriesName:            "Show",
		SeasonID:              "season-1",
		IndexNumber:           1,
		ParentIndexNumber:     1,
		RunTimeTicks:          1000,
		PlaybackPositionTicks: 500,
		IsFavorite:            true,
		Likes:                 &likes,
		HideFromResume:        true,
		Fingerprint:           "type=Episode|name=Episode 1|seriesId=series-1",
		LastSeenAt:            &lastSeen,
	}); err != nil {
		t.Fatalf("save user item data: %v", err)
	}

	favorite := true
	states, err := store.ListPlaybackStates(context.Background(), userID, domain.PlaybackStateFilter{Favorite: &favorite})
	if err != nil {
		t.Fatalf("list favorite states: %v", err)
	}
	if len(states) != 1 || states[0].ItemName != "Episode 1" || states[0].SeriesID != "series-1" || states[0].SeasonID != "season-1" || states[0].RunTimeTicks != 1000 || states[0].Likes == nil || !*states[0].Likes || !states[0].HideFromResume || states[0].LastSeenAt == nil {
		t.Fatalf("unexpected user item data: %#v", states)
	}
	resumable := true
	resumeStates, err := store.ListPlaybackStates(context.Background(), userID, domain.PlaybackStateFilter{Resumable: &resumable})
	if err != nil {
		t.Fatalf("list resumable states: %v", err)
	}
	if len(resumeStates) != 0 {
		t.Fatalf("hide_from_resume item should not be resumable: %#v", resumeStates)
	}

	if err := store.SaveDisplayPreference(context.Background(), domain.DisplayPreference{GatewayUserID: userID, SyntheticUserID: "gateway-user", PreferenceID: "home", Client: "web", PayloadJSON: `{"SortBy":"DateCreated"}`}); err != nil {
		t.Fatalf("save display preference: %v", err)
	}
	preference, err := store.FindDisplayPreference(context.Background(), userID, "home", "web")
	if err != nil {
		t.Fatalf("find display preference: %v", err)
	}
	if preference.PayloadJSON != `{"SortBy":"DateCreated"}` || preference.SyntheticUserID != "gateway-user" {
		t.Fatalf("unexpected display preference: %#v", preference)
	}
}

func TestPlaybackAggregatesAreScopedBySeriesAndSeason(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	userID := createGatewayUser(t, app, "alice", "gateway-user")
	otherUserID := createGatewayUser(t, app, "bob", "gateway-user-2")
	lastPlayed := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)

	states := []domain.PlaybackState{
		{GatewayUserID: userID, SyntheticUserID: "gateway-user", ItemID: "ep-1", SeriesID: "series-1", SeasonID: "season-1", Played: true, LastPlayedDate: &lastPlayed},
		{GatewayUserID: userID, SyntheticUserID: "gateway-user", ItemID: "ep-2", SeriesID: "series-1", SeasonID: "season-1", Played: false},
		{GatewayUserID: userID, SyntheticUserID: "gateway-user", ItemID: "ep-3", SeriesID: "series-1", SeasonID: "season-2", Played: true},
		{GatewayUserID: otherUserID, SyntheticUserID: "gateway-user-2", ItemID: "ep-4", SeriesID: "series-1", SeasonID: "season-1", Played: true},
	}
	for _, state := range states {
		if err := store.SavePlaybackState(context.Background(), state); err != nil {
			t.Fatalf("save playback state: %v", err)
		}
	}

	aggregates, err := store.ListPlaybackAggregates(context.Background(), userID, []string{"series-1"}, []string{"season-1"})
	if err != nil {
		t.Fatalf("list playback aggregates: %v", err)
	}
	series := aggregates.Series["series-1"]
	season := aggregates.Seasons["season-1"]
	if series.KnownItemCount != 3 || series.PlayedCount != 2 || series.LastPlayedDate == nil {
		t.Fatalf("unexpected series aggregate: %#v", series)
	}
	if season.KnownItemCount != 2 || season.PlayedCount != 1 || season.LastPlayedDate == nil {
		t.Fatalf("unexpected season aggregate: %#v", season)
	}
}

func TestPlaybackAggregatesBatchLargeIDListsAndSkipOrphans(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	userID := createGatewayUser(t, app, "alice", "gateway-user")
	orphanedAt := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)
	n := playbackStateItemIDBatchLimit + 1
	seriesIDs := make([]string, 0, n+2)
	seasonIDs := make([]string, 0, n)
	for i := 0; i < n; i++ {
		id := strconv.Itoa(i)
		seriesIDs = append(seriesIDs, "series-"+id)
		seasonIDs = append(seasonIDs, "season-"+id)
		if err := store.SavePlaybackState(context.Background(), domain.PlaybackState{GatewayUserID: userID, SyntheticUserID: "gateway-user", ItemID: "ep-" + id, SeriesID: "series-" + id, SeasonID: "season-" + id, Played: true}); err != nil {
			t.Fatalf("save playback state: %v", err)
		}
	}
	if err := store.SavePlaybackState(context.Background(), domain.PlaybackState{GatewayUserID: userID, SyntheticUserID: "gateway-user", ItemID: "orphan", SeriesID: "series-0", SeasonID: "season-0", Played: true, OrphanedAt: &orphanedAt}); err != nil {
		t.Fatalf("save orphaned playback state: %v", err)
	}
	if err := store.SavePlaybackState(context.Background(), domain.PlaybackState{GatewayUserID: userID, SyntheticUserID: "gateway-user", ItemID: "movie", Played: true}); err != nil {
		t.Fatalf("save movie playback state: %v", err)
	}
	// Duplicates and empty IDs must not double count or match rows with no series.
	seriesIDs = append(seriesIDs, "series-0", "")

	aggregates, err := store.ListPlaybackAggregates(context.Background(), userID, seriesIDs, seasonIDs)
	if err != nil {
		t.Fatalf("list playback aggregates: %v", err)
	}
	if len(aggregates.Series) != n || len(aggregates.Seasons) != n {
		t.Fatalf("aggregates series=%d seasons=%d, want %d each", len(aggregates.Series), len(aggregates.Seasons), n)
	}
	last := strconv.Itoa(n - 1)
	for _, got := range []domain.PlaybackAggregate{aggregates.Series["series-0"], aggregates.Seasons["season-0"], aggregates.Series["series-"+last], aggregates.Seasons["season-"+last]} {
		if got.KnownItemCount != 1 || got.PlayedCount != 1 {
			t.Fatalf("unexpected aggregate: %#v", got)
		}
	}
	if _, ok := aggregates.Series[""]; ok {
		t.Fatal("empty series ID aggregated rows without a series")
	}
}

func TestPlaybackStateBatchLookupIncludesOrphanedRecordsForResolution(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	userID := createGatewayUser(t, app, "alice", "gateway-user")
	orphanedAt := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)
	if err := store.SavePlaybackState(context.Background(), domain.PlaybackState{GatewayUserID: userID, SyntheticUserID: "gateway-user", ItemID: "episode-1", PlaybackPositionTicks: 1000, OrphanedAt: &orphanedAt}); err != nil {
		t.Fatalf("save orphaned playback state: %v", err)
	}
	states, err := store.ListPlaybackStatesByItemIDs(context.Background(), userID, []string{"episode-1"})
	if err != nil {
		t.Fatalf("batch lookup playback state: %v", err)
	}
	state := states["episode-1"]
	if state == nil || state.OrphanedAt == nil || !state.OrphanedAt.Equal(orphanedAt) {
		t.Fatalf("orphaned playback state was not returned for reconciliation: %#v", state)
	}
}

func TestPlaybackStateBatchLookupChunksLargeIDLists(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	userID := createGatewayUser(t, app, "alice", "gateway-user")
	for i := 0; i < playbackStateItemIDBatchLimit+1; i++ {
		id := "item-" + strconv.Itoa(i)
		if err := store.SavePlaybackState(context.Background(), domain.PlaybackState{GatewayUserID: userID, SyntheticUserID: "gateway-user", ItemID: id, PlaybackPositionTicks: int64(i + 1)}); err != nil {
			t.Fatalf("save playback state: %v", err)
		}
	}
	ids := make([]string, 0, playbackStateItemIDBatchLimit+1)
	for i := 0; i < playbackStateItemIDBatchLimit+1; i++ {
		ids = append(ids, "item-"+strconv.Itoa(i))
	}
	states, err := store.ListPlaybackStatesByItemIDs(context.Background(), userID, ids)
	if err != nil {
		t.Fatalf("batch lookup playback states: %v", err)
	}
	lastID := "item-" + strconv.Itoa(playbackStateItemIDBatchLimit)
	last := states[lastID]
	if len(states) != playbackStateItemIDBatchLimit+1 || last == nil || last.PlaybackPositionTicks != int64(playbackStateItemIDBatchLimit+1) {
		t.Fatalf("unexpected chunked states len=%d last=%#v", len(states), last)
	}
}

func TestItemChildCountsAreSingletonByItemID(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	ctx := context.Background()

	if err := store.SaveItemChildCount(ctx, domain.ItemChildCount{ItemID: "show-1", ChildCount: 12}); err != nil {
		t.Fatalf("save initial child count: %v", err)
	}
	if err := store.SaveItemChildCount(ctx, domain.ItemChildCount{ItemID: "show-1", ChildCount: 99}); err != nil {
		t.Fatalf("save replacement child count: %v", err)
	}
	if err := store.SaveItemChildCount(ctx, domain.ItemChildCount{ItemID: "movie-1", ChildCount: 4}); err != nil {
		t.Fatalf("save second item child count: %v", err)
	}
	if err := store.SaveItemChildCount(ctx, domain.ItemChildCount{ItemID: "show-1", ChildCount: 13}); err != nil {
		t.Fatalf("update child count: %v", err)
	}

	itemIDs := make([]string, playbackStateItemIDBatchLimit+1)
	for i := range itemIDs {
		itemIDs[i] = "missing-" + strconv.Itoa(i)
	}
	itemIDs[0] = "show-1"
	itemIDs[len(itemIDs)-1] = "movie-1"
	counts, err := store.ListItemChildCounts(ctx, itemIDs)
	if err != nil {
		t.Fatalf("list child counts: %v", err)
	}
	if len(counts) != 2 || counts["show-1"].ChildCount != 13 || counts["movie-1"].ChildCount != 4 {
		t.Fatalf("unexpected singleton counts: %#v", counts)
	}
	records, err := app.FindRecordsByFilter("item_child_counts", "item_id = 'show-1'", "", 0, 0, nil)
	if err != nil {
		t.Fatalf("query show child counts: %v", err)
	}
	if len(records) != 1 || records[0].GetInt("child_count") != 13 {
		t.Fatalf("show child count records = %#v, want one current record", records)
	}
	collection, err := app.FindCollectionByNameOrId("item_child_counts")
	if err != nil || collection.Fields.GetByName("backend_account_id") != nil {
		t.Fatalf("item_child_counts retained account scope, collection=%#v err=%v", collection, err)
	}
}

func TestSaveItemChildCountsBatchUpserts(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	ctx := context.Background()

	if err := store.SaveItemChildCounts(ctx, []domain.ItemChildCount{
		{ItemID: "show-1", ChildCount: 12},
		{ItemID: "show-2", ChildCount: 8},
		{ItemID: "movie-1", ChildCount: 4},
		{ItemID: "", ChildCount: 1},
		{ItemID: "bad", ChildCount: 0},
		{ItemID: "show-1", ChildCount: 15},
	}); err != nil {
		t.Fatalf("batch save: %v", err)
	}

	counts, err := store.ListItemChildCounts(ctx, []string{"show-1", "show-2", "movie-1", "bad"})
	if err != nil {
		t.Fatalf("list after batch save: %v", err)
	}
	if len(counts) != 3 || counts["show-1"].ChildCount != 15 || counts["show-2"].ChildCount != 8 || counts["movie-1"].ChildCount != 4 {
		t.Fatalf("unexpected counts after batch save: %#v", counts)
	}

	if err := store.SaveItemChildCounts(ctx, []domain.ItemChildCount{
		{ItemID: "show-1", ChildCount: 20},
		{ItemID: "show-3", ChildCount: 7},
	}); err != nil {
		t.Fatalf("batch update: %v", err)
	}

	counts, err = store.ListItemChildCounts(ctx, []string{"show-1", "show-2", "movie-1", "show-3"})
	if err != nil {
		t.Fatalf("list after batch update: %v", err)
	}
	if len(counts) != 4 ||
		counts["show-1"].ChildCount != 20 ||
		counts["show-2"].ChildCount != 8 ||
		counts["movie-1"].ChildCount != 4 ||
		counts["show-3"].ChildCount != 7 {
		t.Fatalf("unexpected counts after batch update: %#v", counts)
	}

	records, err := app.FindRecordsByFilter("item_child_counts", "item_id = 'show-1'", "", 0, 0, nil)
	if err != nil {
		t.Fatalf("query show-1 records: %v", err)
	}
	if len(records) != 1 || records[0].GetInt("child_count") != 20 {
		t.Fatalf("show-1 records = %#v, want one current record", records)
	}
}

func TestSaveItemChildCountsConcurrentUpsert(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	ctx := context.Background()
	const workers = 8
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		go func(n int) {
			errCh <- store.SaveItemChildCounts(ctx, []domain.ItemChildCount{
				{ItemID: "race-show", ChildCount: 10 + n},
				{ItemID: "race-movie", ChildCount: 100 + n},
			})
		}(i)
	}
	for i := 0; i < workers; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent SaveItemChildCounts: %v", err)
		}
	}
	counts, err := store.ListItemChildCounts(ctx, []string{"race-show", "race-movie"})
	if err != nil {
		t.Fatalf("list after concurrent upsert: %v", err)
	}
	if counts["race-show"].ChildCount < 10 || counts["race-movie"].ChildCount < 100 {
		t.Fatalf("unexpected concurrent counts: %#v", counts)
	}
	showRecords, err := app.FindRecordsByFilter("item_child_counts", "item_id = 'race-show'", "", 0, 0, nil)
	if err != nil || len(showRecords) != 1 {
		t.Fatalf("race-show records = %#v err=%v, want singleton", showRecords, err)
	}
}

func TestPathPolicyDefaultAllowAndDeny(t *testing.T) {
	app := newTestApp(t)
	store := New(app)

	decision, err := store.CheckPathPolicy(context.Background(), "GET", "/Videos/1")
	if err != nil {
		t.Fatalf("check default path policy: %v", err)
	}
	if !decision.Allowed || decision.Action != "allow" {
		t.Fatalf("default decision = %#v, want allow", decision)
	}

	policies, err := app.FindCollectionByNameOrId("path_policies")
	if err != nil {
		t.Fatalf("find path_policies: %v", err)
	}
	record := core.NewRecord(policies)
	record.Set("method", "GET")
	record.Set("path", "/Videos/*")
	record.Set("action", "deny")
	record.Set("priority", 10)
	record.Set("enabled", true)
	if err := app.Save(record); err != nil {
		t.Fatalf("save path policy: %v", err)
	}

	for _, path := range []string{"/Videos/1", "/MediaBrowser/Videos/1"} {
		decision, err := store.CheckPathPolicy(context.Background(), "GET", path)
		if err != nil || decision.Allowed || decision.PolicyID != record.Id {
			t.Errorf("policy for %q = %#v, %v, want deny by %s", path, decision, err, record.Id)
		}
	}

	record = core.NewRecord(policies)
	record.Set("method", "POST")
	record.Set("path", "/Sessions/Playing")
	record.Set("action", "allow")
	record.Set("priority", 10)
	record.Set("enabled", true)
	if err := app.Save(record); err != nil {
		t.Fatalf("save allow path policy: %v", err)
	}
	decision, err = store.CheckPathPolicy(context.Background(), "POST", "/Sessions/Playing")
	if err != nil {
		t.Fatalf("check allowed path policy: %v", err)
	}
	if !decision.Allowed || decision.Action != "allow" || decision.PolicyID == "" {
		t.Fatalf("allowed decision = %#v, want allow with policy id", decision)
	}
}

func TestAuditIsWritable(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	userID := createGatewayUser(t, app, "alice", "gateway-user")

	writer, err := app.NonconcurrentDB().(*dbx.DB).Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	recorded := make(chan error, 1)
	go func() {
		recorded <- store.RecordAudit(t.Context(), domain.AuditLog{GatewayUserID: userID, SyntheticUserID: "gateway-user", Event: "login_success", Message: "login succeeded", RemoteIP: "127.0.0.1", Method: "POST", Path: "/Users/AuthenticateByName", Status: 200, ErrorKind: "upstream_read_error", Direction: "upstream", BytesTransferred: 123, DurationMS: 45, UpstreamStatus: 206, ResponseCommitted: true})
	}()
	select {
	case err := <-recorded:
		if err != nil {
			t.Fatalf("record audit: %v", err)
		}
	case <-time.After(time.Second):
		_ = writer.Rollback()
		<-recorded
		t.Fatal("record audit waited for the held write connection")
	}
	_ = writer.Rollback()
	store.CloseAudits(t.Context())

	audits, err := app.FindRecordsByFilter("audit_logs", "gateway_user = {:gatewayUserID} && event = 'login_success'", "", 0, 0, dbx.Params{"gatewayUserID": userID})
	if err != nil {
		t.Fatalf("query audit logs: %v", err)
	}
	if len(audits) != 1 {
		t.Fatalf("audit records = %d, want 1", len(audits))
	}
	if audits[0].GetString("synthetic_user_id") != "gateway-user" || audits[0].GetString("method") != "POST" || audits[0].GetString("path") != "/Users/AuthenticateByName" || audits[0].GetInt("status") != 200 || audits[0].GetString("error_kind") != "upstream_read_error" || audits[0].GetString("direction") != "upstream" || audits[0].GetInt("bytes_transferred") != 123 || audits[0].GetInt("duration_ms") != 45 || audits[0].GetInt("upstream_status") != 206 || !audits[0].GetBool("response_committed") {
		t.Fatalf("audit details not persisted: %#v", audits[0])
	}
}

func TestSessionPersistsGatewayOnlyFieldsAndRevokes(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	userID := createGatewayUser(t, app, "alice", "gateway-user")
	user, err := store.AuthenticateGatewayUser(t.Context(), "alice", "test-pass")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)
	session := &domain.Session{
		GatewayTokenHash: "hash",
		GatewayUserID:    userID,
		GatewayUsername:  "alice",
		SyntheticUserID:  "gateway-user",
		Client:           "Emby Web",
		Device:           "Desktop",
		DeviceID:         "device-1",
		Version:          "4.8.0",
		RemoteIP:         "192.0.2.1",
		ExpiresAt:        now.Add(time.Hour),
	}
	if err := store.SaveSession(t.Context(), session, user.AuthFingerprint); err != nil {
		t.Fatalf("save session: %v", err)
	}
	saved, err := app.FindFirstRecordByData("gateway_sessions", "gateway_token_hash", "hash")
	if err != nil {
		t.Fatalf("find raw session: %v", err)
	}
	collection, err := app.FindCollectionByNameOrId("gateway_sessions")
	if err != nil {
		t.Fatalf("find gateway_sessions collection: %v", err)
	}
	for _, field := range []string{
		"backend_account", "backend_token", "backend_server_id", "backend_base_url", "backend_user_id", "backend_username",
		"backend_user_agent", "backend_authorization_client", "backend_authorization_device", "backend_authorization_device_id", "backend_authorization_version", "backend_token_encrypted",
	} {
		if collection.Fields.GetByName(field) != nil || saved.GetRaw(field) != nil {
			t.Fatalf("gateway_sessions retained upstream field %q: schema=%#v raw=%#v", field, collection.Fields.GetByName(field), saved.GetRaw(field))
		}
	}

	found, err := store.FindSessionByTokenHash(context.Background(), "hash")
	if err != nil {
		t.Fatalf("find session: %v", err)
	}
	if found.GatewayUserID != userID || found.GatewayUsername != "alice" || found.SyntheticUserID != "gateway-user" || found.Client != "Emby Web" || found.Device != "Desktop" || found.DeviceID != "device-1" || found.Version != "4.8.0" || found.RemoteIP != "192.0.2.1" || !found.ExpiresAt.Equal(session.ExpiresAt) {
		t.Fatalf("unexpected hydrated gateway session: %#v", found)
	}
	if err := store.RevokeSession(context.Background(), "hash"); err != nil {
		t.Fatalf("revoke session: %v", err)
	}
	revoked, err := store.FindSessionByTokenHash(context.Background(), "hash")
	if err != nil || revoked.RevokedAt == nil || !revoked.RevokedAt.After(now) {
		t.Fatalf("revoked session = %#v, %v", revoked, err)
	}
}

func TestSessionTokenExistsExistingMissingAndOperationalError(t *testing.T) {
	app := newTestApp(t)
	store := New(app)
	userID := createGatewayUser(t, app, "alice", "gateway-user")
	authenticated, err := store.AuthenticateGatewayUser(t.Context(), "alice", "test-pass")
	if err != nil {
		t.Fatal(err)
	}

	const tokenHash = "exists-hash-value"
	if err := store.SaveSession(t.Context(), &domain.Session{
		GatewayTokenHash: tokenHash,
		GatewayUserID:    userID,
		GatewayUsername:  "alice",
		SyntheticUserID:  "gateway-user",
		ExpiresAt:        time.Now().UTC().Add(-time.Hour),
	}, authenticated.AuthFingerprint); err != nil {
		t.Fatalf("save session: %v", err)
	}

	exists, err := store.SessionTokenExists(context.Background(), tokenHash)
	if err != nil || !exists {
		t.Fatalf("expired SessionTokenExists = (%v, %v), want (true, nil)", exists, err)
	}
	if session, err := store.FindSessionByTokenHash(t.Context(), tokenHash); err != nil || session == nil || session.Active(time.Now()) {
		t.Fatalf("expired session lookup = (%v, %v), want an inactive session", session, err)
	}

	if err := store.RevokeSession(t.Context(), tokenHash); err != nil {
		t.Fatalf("revoke session: %v", err)
	}
	exists, err = store.SessionTokenExists(t.Context(), tokenHash)
	if err != nil || !exists {
		t.Fatalf("revoked SessionTokenExists = (%v, %v), want (true, nil)", exists, err)
	}

	user, err := app.FindRecordById("users", userID)
	if err != nil {
		t.Fatal(err)
	}
	user.Set("enabled", false)
	if err := app.Save(user); err != nil {
		t.Fatal(err)
	}
	if session, err := store.FindSessionByTokenHash(t.Context(), tokenHash); session != nil || !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("disabled user session lookup = (%v, %v), want (nil, ErrNotFound)", session, err)
	}
	exists, err = store.SessionTokenExists(t.Context(), tokenHash)
	if err != nil || !exists {
		t.Fatalf("disabled user's SessionTokenExists = (%v, %v), want (true, nil)", exists, err)
	}

	exists, err = store.SessionTokenExists(context.Background(), "missing-hash-value")
	if err != nil || exists {
		t.Fatalf("missing SessionTokenExists = (%v, %v), want (false, nil)", exists, err)
	}

	// Deterministic schema break: delete the sessions collection so existence
	// checks surface an operational error rather than false.
	collection, err := app.FindCollectionByNameOrId("gateway_sessions")
	if err != nil {
		t.Fatalf("find gateway_sessions: %v", err)
	}
	if err := app.Delete(collection); err != nil {
		t.Fatalf("delete gateway_sessions collection: %v", err)
	}
	exists, err = store.SessionTokenExists(context.Background(), tokenHash)
	if err == nil {
		t.Fatal("operational SessionTokenExists error = nil, want non-nil")
	}
	if exists {
		t.Fatal("operational SessionTokenExists returned exists=true")
	}
	if session, err := store.FindSessionByTokenHash(t.Context(), tokenHash); session != nil || err == nil || errors.Is(err, domain.ErrNotFound) {
		t.Errorf("broken schema session lookup = (%v, %v), want an operational error", session, err)
	}
}

func newTestApp(t *testing.T) core.App {
	t.Helper()
	app, err := tests.NewTestAppWithConfig(core.BaseAppConfig{
		DataDir:       t.TempDir(),
		EncryptionEnv: "test",
	})
	if err != nil {
		t.Fatalf("new test app: %v", err)
	}
	t.Cleanup(app.Cleanup)
	if err := pbschema.Ensure(app); err != nil {
		t.Fatalf("ensure schema: %v", err)
	}
	return app
}

func createGatewayUser(t *testing.T, app core.App, username, syntheticUserID string) string {
	t.Helper()
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatalf("find users: %v", err)
	}
	record := core.NewRecord(users)
	record.Set("username", username)
	record.Set("email", username+"@example.com")
	record.Set("synthetic_user_id", syntheticUserID)
	record.Set("enabled", true)
	record.SetPassword("test-pass")
	if err := app.Save(record); err != nil {
		t.Fatalf("save gateway user: %v", err)
	}
	return record.Id
}

// TestRecordMappingsRoundTripParity pins the PocketBase→domain mappings that
// P41 kept. They read the columns the write path sets, so a renamed column or a
// changed presence rule fails here instead of silently dropping state.
func TestRecordMappingsRoundTripParity(t *testing.T) {
	t.Parallel()
	app := newTestApp(t)
	store := New(app)
	ctx := t.Context()

	loginAt := time.Date(2026, 7, 20, 8, 0, 0, 0, time.UTC)
	source := createUpstreamSource(t, app)
	for column, value := range map[string]any{
		"server_name": "Emby", "server_version": "4.8.11.0", "backend_user_id": "backend-user",
		"backend_token": "backend-token", "auth_generation_id": "generation",
		"token_updated_at": loginAt, "last_login_at": loginAt, "last_login_error": "stale login error",
	} {
		source.Set(column, value)
	}
	if err := app.Save(source); err != nil {
		t.Fatalf("save source: %v", err)
	}
	createUpstreamEndpoint(t, app, source.Id, "primary", "https://emby.example/base", true)

	runtime, err := store.LoadDefaultUpstreamRuntime(ctx)
	if err != nil {
		t.Fatalf("load runtime: %v", err)
	}
	src := runtime.Source
	wantIdentity := domain.BackendClientIdentity{UserAgent: "agent", Client: "client", Device: "device", DeviceID: "device-id", Version: "1.0"}
	if src.ServerName != "Emby" || src.ServerVersion != "4.8.11.0" || src.BackendToken != "backend-token" || src.AuthGenerationID != "generation" || src.LastLoginError != "stale login error" || src.ClientIdentity != wantIdentity || src.TokenUpdatedAt == nil || !src.TokenUpdatedAt.Equal(loginAt) {
		t.Fatalf("source mapping = %#v", src)
	}
	endpoint, err := runtime.DefaultEndpoint()
	if err != nil || endpoint.Key != "primary" || !endpoint.Enabled || !endpoint.Default {
		t.Fatalf("endpoint mapping = %#v, %v", endpoint, err)
	}
}
