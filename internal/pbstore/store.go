package pbstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
	"github.com/xxxbrian/emby-auth-gateway/internal/pathpolicy"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
)

type Store struct {
	app core.App
}

const playbackStateItemIDBatchLimit = 50

const nextUpstreamUpdated = `max(strftime('%Y-%m-%d %H:%M:%fZ', 'now'), coalesce(strftime('%Y-%m-%d %H:%M:%fZ', updated, '+0.001 seconds'), ''))`

func New(app core.App) *Store {
	return &Store{app: app}
}

func (s *Store) LoadDefaultUpstreamRuntime(ctx context.Context) (*gateway.UpstreamRuntime, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var runtime *gateway.UpstreamRuntime
	load := func(tx *dbx.Tx) error {
		var err error
		runtime, err = loadDefaultUpstreamRuntime(ctx, s.app, tx)
		return err
	}
	var err error
	switch db := s.app.ConcurrentDB().(type) {
	case *dbx.DB:
		err = db.TransactionalContext(ctx, &sql.TxOptions{ReadOnly: true}, load)
	case *dbx.Tx:
		err = load(db)
	default:
		return nil, fmt.Errorf("%w: upstream read pool unavailable", gateway.ErrStoreUnavailable)
	}
	if err != nil {
		return nil, classifyUpstreamStoreError(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return runtime, nil
}

func (s *Store) CompareAndSwapUpstreamAuth(ctx context.Context, update gateway.UpstreamAuthUpdate) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := gateway.ValidateUpstreamAuthUpdate(update); err != nil {
		return err
	}
	return s.writeUpstreamAuth(ctx, update.ExpectedRuntime, func(tx core.App, _ *gateway.UpstreamRuntime) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		at := update.AuthenticatedAt.UTC().Format(types.DefaultDateLayout)
		result, err := tx.DB().NewQuery(`UPDATE upstream_sources
			SET auth_generation_id = {:generationID}, backend_authorization_device_id = {:deviceID}, backend_user_id = {:backendUserID}, backend_token = {:backendToken}, token_updated_at = {:authenticatedAt}, last_login_at = {:authenticatedAt}, last_login_error = '', updated = ` + nextUpstreamUpdated + `
			WHERE id = {:sourceID} AND key = 'default' AND auth_generation_id = {:expectedGenerationID}`).
			WithContext(ctx).
			Bind(dbx.Params{
				"generationID": update.GenerationID, "deviceID": update.DeviceID, "backendUserID": update.BackendUserID,
				"backendToken": update.BackendToken, "authenticatedAt": at, "sourceID": update.SourceID,
				"expectedGenerationID": update.ExpectedGenerationID,
			}).Execute()
		if err != nil {
			return fmt.Errorf("%w: update upstream authentication: %w", gateway.ErrStoreUnavailable, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("%w: inspect upstream authentication update: %w", gateway.ErrStoreUnavailable, err)
		}
		if affected == 1 {
			return ctx.Err()
		}
		runtime, loadErr := loadDefaultUpstreamRuntime(ctx, tx, tx.ConcurrentDB())
		if loadErr != nil {
			return loadErr
		}
		if runtime.Source.ID != update.SourceID {
			return gateway.ErrUpstreamNotFound
		}
		return gateway.ErrUpstreamAuthConflict
	})
}

func (s *Store) UpdateUpstreamServerInfo(ctx context.Context, update gateway.UpstreamServerInfoUpdate) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := gateway.ValidateUpstreamServerInfoUpdate(update); err != nil {
		return err
	}
	err := s.app.RunInTransaction(func(tx core.App) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		checkedAt := update.CheckedAt.UTC().Truncate(time.Millisecond).Format(types.DefaultDateLayout)
		result, err := tx.DB().NewQuery(`UPDATE upstream_sources
			SET server_name = CASE WHEN {:serverName} <> '' THEN {:serverName} ELSE server_name END,
				server_version = CASE WHEN {:serverVersion} <> '' THEN {:serverVersion} ELSE server_version END,
				version_checked_at = {:checkedAt},
				updated = ` + nextUpstreamUpdated + `
			WHERE id = {:sourceID} AND key = 'default' AND server_id = {:serverID}`).
			WithContext(ctx).
			Bind(dbx.Params{
				"sourceID": update.SourceID, "serverID": update.ServerID, "serverName": update.ServerName,
				"serverVersion": update.ServerVersion, "checkedAt": checkedAt,
			}).Execute()
		if err != nil {
			return fmt.Errorf("%w: update upstream server info: %w", gateway.ErrStoreUnavailable, err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("%w: inspect upstream server info update: %w", gateway.ErrStoreUnavailable, err)
		}
		if affected == 1 {
			return ctx.Err()
		}
		runtime, loadErr := loadDefaultUpstreamRuntime(ctx, tx, tx.ConcurrentDB())
		if loadErr != nil {
			return loadErr
		}
		if runtime.Source.ID != update.SourceID {
			return gateway.ErrUpstreamNotFound
		}
		return gateway.ErrUpstreamServerInfoConflict
	})
	return classifyUpstreamStoreError(ctx, err)
}

// RecordUpstreamAuthFailure writes a redacted status for the attempted configuration.
func (s *Store) RecordUpstreamAuthFailure(ctx context.Context, expected *gateway.UpstreamRuntime, attemptedAt time.Time, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if expected == nil || attemptedAt.IsZero() || message == "" {
		return gateway.ErrBadRequest
	}
	return s.writeUpstreamAuth(ctx, expected, func(tx core.App, current *gateway.UpstreamRuntime) error {
		at := attemptedAt.UTC().Truncate(time.Millisecond)
		if current.Source.LastLoginAt != nil && current.Source.LastLoginAt.After(at) {
			return gateway.ErrUpstreamAuthConflict
		}
		_, err := tx.DB().Update("upstream_sources", dbx.Params{
			"last_login_at": at.Format(types.DefaultDateLayout), "last_login_error": message,
			"updated": dbx.NewExp(nextUpstreamUpdated),
		}, dbx.HashExp{"id": expected.Source.ID, "key": "default", "auth_generation_id": expected.Source.AuthGenerationID}).WithContext(ctx).Execute()
		if err != nil {
			return err
		}
		return ctx.Err()
	})
}

func (s *Store) writeUpstreamAuth(ctx context.Context, expected *gateway.UpstreamRuntime, write func(core.App, *gateway.UpstreamRuntime) error) error {
	err := s.app.RunInTransaction(func(tx core.App) error {
		if expected == nil {
			return write(tx, nil)
		}
		current, err := loadDefaultUpstreamRuntime(ctx, tx, tx.ConcurrentDB())
		if err != nil {
			return err
		}
		if current.Source.ID != expected.Source.ID {
			return gateway.ErrUpstreamNotFound
		}
		if !current.MatchesAuthConfiguration(expected) {
			return gateway.ErrUpstreamAuthConflict
		}
		return write(tx, current)
	})
	return classifyUpstreamStoreError(ctx, err)
}

func classifyUpstreamStoreError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return contextErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || isGatewayDomainError(err) {
		return err
	}
	return fmt.Errorf("%w: %w", gateway.ErrStoreUnavailable, err)
}

func isGatewayDomainError(err error) bool {
	return errors.Is(err, gateway.ErrInvalidCredentials) || errors.Is(err, gateway.ErrNotFound) || errors.Is(err, gateway.ErrDisabled) || errors.Is(err, gateway.ErrUnauthorized) || errors.Is(err, gateway.ErrBadRequest) || errors.Is(err, gateway.ErrUpstreamNotFound) || errors.Is(err, gateway.ErrInvalidUpstreamTopology) || errors.Is(err, gateway.ErrUpstreamAuthConflict) || errors.Is(err, gateway.ErrUpstreamServerInfoConflict) || errors.Is(err, gateway.ErrStoreUnavailable)
}

func loadDefaultUpstreamRuntime(ctx context.Context, app core.App, db dbx.Builder) (*gateway.UpstreamRuntime, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sourceCollection, err := app.FindCachedCollectionByNameOrId("upstream_sources")
	if err != nil {
		return nil, fmt.Errorf("%w: upstream_sources: %w", gateway.ErrStoreUnavailable, err)
	}
	endpointCollection, err := app.FindCachedCollectionByNameOrId("upstream_endpoints")
	if err != nil {
		return nil, fmt.Errorf("%w: upstream_endpoints: %w", gateway.ErrStoreUnavailable, err)
	}
	sources, err := loadUpstreamRecords(ctx, db, sourceCollection)
	if err != nil {
		return nil, fmt.Errorf("%w: load upstream sources: %w", gateway.ErrStoreUnavailable, err)
	}
	endpointRecords, err := loadUpstreamRecords(ctx, db, endpointCollection)
	if err != nil {
		return nil, fmt.Errorf("%w: load upstream endpoints: %w", gateway.ErrStoreUnavailable, err)
	}
	if len(sources) == 0 && len(endpointRecords) == 0 {
		return nil, gateway.ErrUpstreamNotFound
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("%w: endpoints without source", gateway.ErrInvalidUpstreamTopology)
	}
	if len(sources) != 1 {
		return nil, fmt.Errorf("%w: expected one source", gateway.ErrInvalidUpstreamTopology)
	}
	source := upstreamSourceFromRecord(sources[0])
	endpoints := make(gateway.UpstreamEndpoints, 0, len(endpointRecords))
	for _, record := range endpointRecords {
		endpoint := gateway.UpstreamEndpoint{
			ID:                  record.Id,
			SourceID:            record.GetString("source"),
			Key:                 record.GetString("key"),
			BaseURL:             record.GetString("base_url"),
			Enabled:             record.GetBool("enabled"),
			Default:             record.GetBool("is_default"),
			WebSocketCapable:    record.GetBool("websocket_capable"),
			WebSocketProbeError: record.GetString("websocket_probe_error"),
		}
		if probedAt := record.GetDateTime("websocket_probed_at"); !probedAt.IsZero() {
			t := probedAt.Time()
			endpoint.WebSocketProbedAt = &t
		}
		if err := gateway.ValidateUpstreamEndpoint(source.ID, endpoint); err != nil {
			return nil, err
		}
		endpoints = append(endpoints, endpoint)
	}
	if err := gateway.ValidateUpstreamEndpoints(source.ID, endpoints); err != nil {
		return nil, err
	}
	runtime := &gateway.UpstreamRuntime{Source: source, Endpoints: endpoints}
	if err := gateway.ValidateUpstreamRuntime(*runtime); err != nil {
		return nil, err
	}
	return runtime, nil
}

func loadUpstreamRecords(ctx context.Context, db dbx.Builder, collection *core.Collection) ([]*core.Record, error) {
	var rows []dbx.NullStringMap
	if err := db.Select().From(collection.Name).WithContext(ctx).All(&rows); err != nil {
		return nil, err
	}
	records := make([]*core.Record, 0, len(rows))
	for _, row := range rows {
		record := core.NewRecord(collection)
		for _, field := range collection.Fields {
			name := field.GetName()
			if column := row[name]; column.Valid {
				value, err := field.PrepareValue(record, column.String)
				if err != nil {
					return nil, err
				}
				record.SetRaw(name, value)
			}
		}
		records = append(records, record)
	}
	return records, nil
}

func upstreamSourceFromRecord(record *core.Record) gateway.UpstreamSource {
	var versionCheckedAt, tokenUpdatedAt, lastLoginAt *time.Time
	if !record.GetDateTime("version_checked_at").IsZero() {
		t := record.GetDateTime("version_checked_at").Time()
		versionCheckedAt = &t
	}
	if !record.GetDateTime("token_updated_at").IsZero() {
		t := record.GetDateTime("token_updated_at").Time()
		tokenUpdatedAt = &t
	}
	if !record.GetDateTime("last_login_at").IsZero() {
		t := record.GetDateTime("last_login_at").Time()
		lastLoginAt = &t
	}
	return gateway.UpstreamSource{
		ID: record.Id, Key: record.GetString("key"), ServerID: record.GetString("server_id"), ServerName: record.GetString("server_name"), ServerVersion: record.GetString("server_version"), VersionCheckedAt: versionCheckedAt,
		BackendUsername: record.GetString("backend_username"), BackendPassword: record.GetString("backend_password"), BackendUserID: record.GetString("backend_user_id"), BackendToken: record.GetString("backend_token"), AuthGenerationID: record.GetString("auth_generation_id"), TokenUpdatedAt: tokenUpdatedAt, LastLoginAt: lastLoginAt, LastLoginError: record.GetString("last_login_error"),
		ClientIdentity: gateway.BackendClientIdentity{UserAgent: record.GetString("backend_user_agent"), Client: record.GetString("backend_authorization_client"), Device: record.GetString("backend_authorization_device"), DeviceID: record.GetString("backend_authorization_device_id"), Version: record.GetString("backend_authorization_version")},
	}
}

func (s *Store) AuthenticateGatewayUser(ctx context.Context, username, password string) (*gateway.GatewayUser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	collection, err := s.app.FindCachedCollectionByNameOrId("users")
	if err != nil {
		return nil, err
	}
	record := &core.Record{}
	err = s.app.RecordQuery(collection).Where(dbx.HashExp{"username": username}).Limit(1).WithContext(ctx).One(record)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, gateway.ErrInvalidCredentials
	}
	if err != nil {
		return nil, err
	}
	if !record.GetBool("enabled") || !record.ValidatePassword(password) {
		return nil, gateway.ErrInvalidCredentials
	}
	user := userFromRecord(record)
	user.AuthFingerprint = gateway.HashToken(record.TokenKey())
	return user, nil
}

func (s *Store) FindGatewayUserByUsername(ctx context.Context, username string) (*gateway.GatewayUser, error) {
	record, err := s.app.FindFirstRecordByData("users", "username", username)
	if err != nil {
		return nil, gateway.ErrNotFound
	}
	return userFromRecord(record), nil
}

func (s *Store) ListPublicUsers(ctx context.Context) ([]gateway.GatewayUser, error) {
	records, err := s.app.FindAllRecords("users", dbx.HashExp{"enabled": true})
	if err != nil {
		return nil, err
	}
	users := make([]gateway.GatewayUser, 0, len(records))
	for _, record := range records {
		users = append(users, *userFromRecord(record))
	}
	return users, nil
}

func (s *Store) FindUserBySyntheticID(ctx context.Context, syntheticID string) (*gateway.GatewayUser, error) {
	record, err := s.app.FindFirstRecordByData("users", "synthetic_user_id", syntheticID)
	if err != nil {
		return nil, gateway.ErrNotFound
	}
	if !record.GetBool("enabled") {
		return nil, gateway.ErrDisabled
	}
	return userFromRecord(record), nil
}

func (s *Store) RecordAudit(ctx context.Context, entry gateway.AuditLog) error {
	collection, err := s.app.FindCollectionByNameOrId("audit_logs")
	if err != nil {
		return err
	}
	record := core.NewRecord(collection)
	if entry.GatewayUserID != "" {
		record.Set("gateway_user", entry.GatewayUserID)
	}
	record.Set("synthetic_user_id", entry.SyntheticUserID)
	record.Set("event", entry.Event)
	record.Set("message", entry.Message)
	record.Set("remote_ip", entry.RemoteIP)
	record.Set("method", entry.Method)
	record.Set("path", entry.Path)
	record.Set("status", entry.Status)
	record.Set("error_kind", entry.ErrorKind)
	record.Set("direction", entry.Direction)
	record.Set("bytes_transferred", entry.BytesTransferred)
	record.Set("duration_ms", entry.DurationMS)
	record.Set("upstream_status", entry.UpstreamStatus)
	record.Set("response_committed", entry.ResponseCommitted)
	return s.app.Save(record)
}

func (s *Store) CheckPathPolicy(ctx context.Context, method, relativePath string) (gateway.PathPolicyDecision, error) {
	policies, err := s.enabledPathPolicies()
	if err != nil {
		return gateway.PathPolicyDecision{}, err
	}
	return pathpolicy.Decide(policies, method, relativePath), nil
}

// ListRouteRules returns enabled upstream routing rules.
func (s *Store) ListRouteRules(ctx context.Context) ([]gateway.RouteRule, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	records, err := s.app.FindRecordsByFilter("route_rules", "enabled = true", "-priority", 0, 0)
	if err != nil {
		return nil, err
	}
	out := make([]gateway.RouteRule, 0, len(records))
	for _, record := range records {
		out = append(out, gateway.RouteRule{
			ID:        record.Id,
			Method:    record.GetString("method"),
			Path:      record.GetString("path"),
			Transport: record.GetString("transport"),
			Target:    record.GetString("target"),
			Priority:  record.GetInt("priority"),
			Enabled:   record.GetBool("enabled"),
			Reason:    record.GetString("reason"),
		})
	}
	return out, nil
}

func (s *Store) RecordPlaybackEvent(ctx context.Context, event gateway.PlaybackEvent) error {
	collection, err := s.app.FindCollectionByNameOrId("playback_events")
	if err != nil {
		return err
	}
	record := core.NewRecord(collection)
	record.Set("gateway_user", event.GatewayUserID)
	record.Set("synthetic_user_id", event.SyntheticUserID)
	record.Set("item_id", event.ItemID)
	record.Set("item_name", event.ItemName)
	record.Set("event", event.Event)
	record.Set("playback_position_ticks", event.PositionTicks)
	if event.Played != nil {
		record.Set("played", *event.Played)
	}
	if event.PlayedPercentage != nil {
		record.Set("played_percentage", *event.PlayedPercentage)
	}
	record.Set("remote_ip", event.RemoteIP)
	if !event.CreatedAt.IsZero() {
		record.Set("occurred_at", event.CreatedAt)
	} else {
		record.Set("occurred_at", time.Now().UTC())
	}
	return s.app.Save(record)
}

func (s *Store) FindPlaybackState(ctx context.Context, gatewayUserID, itemID string) (*gateway.PlaybackState, error) {
	records, err := s.app.FindRecordsByFilter(
		"user_item_data",
		"gateway_user = {:gatewayUserID} && item_id = {:itemID}",
		"",
		1,
		0,
		dbx.Params{"gatewayUserID": gatewayUserID, "itemID": itemID},
	)
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, gateway.ErrNotFound
	}
	return playbackStateFromRecord(records[0]), nil
}

func (s *Store) ListPlaybackStatesByItemIDs(ctx context.Context, gatewayUserID string, itemIDs []string) (map[string]*gateway.PlaybackState, error) {
	if len(itemIDs) == 0 {
		return map[string]*gateway.PlaybackState{}, nil
	}
	states := map[string]*gateway.PlaybackState{}
	for start := 0; start < len(itemIDs); start += playbackStateItemIDBatchLimit {
		end := start + playbackStateItemIDBatchLimit
		if end > len(itemIDs) {
			end = len(itemIDs)
		}
		batchStates, err := s.listPlaybackStatesByItemIDBatch(ctx, gatewayUserID, itemIDs[start:end])
		if err != nil {
			return nil, err
		}
		for id, state := range batchStates {
			states[id] = state
		}
	}
	return states, nil
}

func (s *Store) listPlaybackStatesByItemIDBatch(ctx context.Context, gatewayUserID string, itemIDs []string) (map[string]*gateway.PlaybackState, error) {
	filterParts := make([]string, 0, len(itemIDs))
	params := dbx.Params{"gatewayUserID": gatewayUserID}
	for i, itemID := range itemIDs {
		if itemID == "" {
			continue
		}
		name := fmt.Sprintf("itemID%d", i)
		filterParts = append(filterParts, "item_id = {:"+name+"}")
		params[name] = itemID
	}
	if len(filterParts) == 0 {
		return map[string]*gateway.PlaybackState{}, nil
	}
	records, err := s.app.FindRecordsByFilter(
		"user_item_data",
		"gateway_user = {:gatewayUserID} && ("+strings.Join(filterParts, " || ")+")",
		"",
		0,
		0,
		params,
	)
	if err != nil {
		return nil, err
	}
	states := make(map[string]*gateway.PlaybackState, len(records))
	for _, record := range records {
		state := playbackStateFromRecord(record)
		states[state.ItemID] = state
	}
	return states, nil
}

func (s *Store) SetEpisodesPlayed(ctx context.Context, gatewayUserID string, itemIDs []string, played bool, resolve func(*gateway.PlaybackState) error) error {
	for batch := range slices.Chunk(itemIDs, playbackStateItemIDBatchLimit) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.app.RunInTransaction(func(tx core.App) error {
			store := New(tx)
			states, err := store.listPlaybackStatesByItemIDBatch(ctx, gatewayUserID, batch)
			if err != nil {
				return err
			}
			changed := make([]any, 0, len(batch))
			for _, id := range batch {
				state := states[id]
				if state == nil {
					state = &gateway.PlaybackState{GatewayUserID: gatewayUserID, ItemID: id}
				}
				before := *state
				if err := resolve(state); err != nil {
					return err
				}
				state.BoundDisplayNames(before)
				if state.ID == "" {
					record, err := newPlaybackRecord(tx, gatewayUserID, id)
					if err != nil {
						return err
					}
					if err := savePlaybackRecord(ctx, tx, record, state); err != nil {
						return err
					}
				} else if state.ItemResolutionChangedFrom(before) {
					if err := store.updatePlaybackResolution(ctx, playbackResolutionParams(*state)); err != nil {
						return err
					}
				}
				if state.Played != played || (!played && (state.PlaybackPositionTicks != 0 || state.PlayedPercentage != nil)) {
					changed = append(changed, id)
				}
			}
			if len(changed) == 0 {
				return nil
			}
			at := time.Now().UTC().Format(types.DefaultDateLayout)
			fields := dbx.Params{
				"played": played, "playback_position_ticks": 0,
				"played_percentage": 0, "played_percentage_set": played, "updated": at,
			}
			if played {
				fields["played_percentage"] = 100
				fields["last_played_date"] = at
				fields["play_count"] = dbx.NewExp("play_count + 1")
			}
			where := dbx.And(dbx.HashExp{"gateway_user": gatewayUserID}, dbx.In("item_id", changed...))
			_, err = tx.DB().Update("user_item_data", fields, where).WithContext(ctx).Execute()
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ListPlaybackAggregates(ctx context.Context, gatewayUserID string, seriesIDs, seasonIDs []string) (gateway.PlaybackAggregates, error) {
	aggregates := gateway.PlaybackAggregates{Series: map[string]gateway.PlaybackAggregate{}, Seasons: map[string]gateway.PlaybackAggregate{}}
	if err := s.addPlaybackAggregatesBy(ctx, gatewayUserID, "series_id", seriesIDs, aggregates.Series); err != nil {
		return aggregates, err
	}
	if err := s.addPlaybackAggregatesBy(ctx, gatewayUserID, "season_id", seasonIDs, aggregates.Seasons); err != nil {
		return aggregates, err
	}
	return aggregates, nil
}

// addPlaybackAggregatesBy aggregates the user's non-orphaned rows whose
// field (series_id or season_id) is one of ids. It queries in batches so the
// (gateway_user, field) index serves each lookup and the filter stays within
// SQLite expression limits.
func (s *Store) addPlaybackAggregatesBy(ctx context.Context, gatewayUserID, field string, ids []string, into map[string]gateway.PlaybackAggregate) error {
	set := stringSet(ids)
	unique := make([]string, 0, len(set))
	for id := range set {
		unique = append(unique, id)
	}
	sort.Strings(unique)
	for start := 0; start < len(unique); start += playbackStateItemIDBatchLimit {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch := unique[start:min(start+playbackStateItemIDBatchLimit, len(unique))]
		filterParts := make([]string, 0, len(batch))
		params := dbx.Params{"gatewayUserID": gatewayUserID}
		for i, id := range batch {
			name := fmt.Sprintf("id%d", i)
			filterParts = append(filterParts, field+" = {:"+name+"}")
			params[name] = id
		}
		records, err := s.app.FindRecordsByFilter(
			"user_item_data",
			"gateway_user = {:gatewayUserID} && ("+strings.Join(filterParts, " || ")+")",
			"",
			0,
			0,
			params,
		)
		if err != nil {
			return err
		}
		for _, record := range records {
			state := playbackStateFromRecord(record)
			if state.OrphanedAt != nil {
				continue
			}
			key := record.GetString(field)
			into[key] = gateway.AddPlaybackAggregate(into[key], *state)
		}
	}
	return nil
}

func (s *Store) ListItemChildCounts(ctx context.Context, itemIDs []string) (map[string]gateway.ItemChildCount, error) {
	counts := map[string]gateway.ItemChildCount{}
	if len(itemIDs) == 0 {
		return counts, nil
	}
	for start := 0; start < len(itemIDs); start += playbackStateItemIDBatchLimit {
		end := start + playbackStateItemIDBatchLimit
		if end > len(itemIDs) {
			end = len(itemIDs)
		}
		batch, err := s.listItemChildCountBatch(ctx, itemIDs[start:end])
		if err != nil {
			return nil, err
		}
		for itemID, count := range batch {
			counts[itemID] = count
		}
	}
	return counts, nil
}

func (s *Store) listItemChildCountBatch(ctx context.Context, itemIDs []string) (map[string]gateway.ItemChildCount, error) {
	filterParts := make([]string, 0, len(itemIDs))
	params := dbx.Params{}
	for i, itemID := range itemIDs {
		if itemID == "" {
			continue
		}
		name := fmt.Sprintf("itemID%d", i)
		filterParts = append(filterParts, "item_id = {:"+name+"}")
		params[name] = itemID
	}
	if len(filterParts) == 0 {
		return map[string]gateway.ItemChildCount{}, nil
	}
	records, err := s.app.FindRecordsByFilter(
		"item_child_counts",
		strings.Join(filterParts, " || "),
		"",
		0,
		0,
		params,
	)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]gateway.ItemChildCount, len(records))
	for _, record := range records {
		count := itemChildCountFromRecord(record)
		counts[count.ItemID] = count
	}
	return counts, nil
}

func (s *Store) SaveItemChildCount(ctx context.Context, count gateway.ItemChildCount) error {
	return s.SaveItemChildCounts(ctx, []gateway.ItemChildCount{count})
}

func (s *Store) SaveItemChildCounts(ctx context.Context, counts []gateway.ItemChildCount) error {
	// Dedupe by ItemID (last wins) while filtering invalid entries.
	deduped := make([]gateway.ItemChildCount, 0, len(counts))
	indexByItemID := map[string]int{}
	for _, count := range counts {
		if count.ItemID == "" || count.ChildCount <= 0 {
			continue
		}
		if idx, ok := indexByItemID[count.ItemID]; ok {
			deduped[idx] = count
			continue
		}
		indexByItemID[count.ItemID] = len(deduped)
		deduped = append(deduped, count)
	}
	if len(deduped) == 0 {
		return nil
	}

	itemIDs := make([]string, len(deduped))
	for i, count := range deduped {
		itemIDs[i] = count.ItemID
	}
	existing, err := s.findItemChildCountRecords(ctx, itemIDs)
	if err != nil {
		return err
	}

	// Best-effort per entry: one failure must not prevent later valid counts
	// from being written (matches pre-batch independent SaveItemChildCount calls).
	var collection *core.Collection
	var firstErr error
	for _, count := range deduped {
		if err := s.upsertItemChildCount(ctx, count, existing, &collection); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *Store) upsertItemChildCount(ctx context.Context, count gateway.ItemChildCount, existing map[string]*core.Record, collection **core.Collection) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	record := existing[count.ItemID]
	if record == nil {
		if *collection == nil {
			c, err := s.app.FindCollectionByNameOrId("item_child_counts")
			if err != nil {
				return err
			}
			*collection = c
		}
		record = core.NewRecord(*collection)
		record.Set("item_id", count.ItemID)
	}
	record.Set("child_count", count.ChildCount)
	if err := s.app.Save(record); err != nil {
		if record.IsNew() && isUniqueConstraintError(err) {
			// Concurrent create: reload and update the winner row.
			records, loadErr := s.app.FindRecordsByFilter(
				"item_child_counts",
				"item_id = {:itemID}",
				"",
				1,
				0,
				dbx.Params{"itemID": count.ItemID},
			)
			if loadErr != nil {
				return loadErr
			}
			if len(records) == 0 {
				return err
			}
			record = records[0]
			record.Set("child_count", count.ChildCount)
			return s.app.Save(record)
		}
		return err
	}
	existing[count.ItemID] = record
	return nil
}

func (s *Store) findItemChildCountRecords(ctx context.Context, itemIDs []string) (map[string]*core.Record, error) {
	recordsByItemID := map[string]*core.Record{}
	if len(itemIDs) == 0 {
		return recordsByItemID, nil
	}
	for start := 0; start < len(itemIDs); start += playbackStateItemIDBatchLimit {
		end := start + playbackStateItemIDBatchLimit
		if end > len(itemIDs) {
			end = len(itemIDs)
		}
		filterParts := make([]string, 0, end-start)
		params := dbx.Params{}
		for i, itemID := range itemIDs[start:end] {
			if itemID == "" {
				continue
			}
			name := fmt.Sprintf("itemID%d", i)
			filterParts = append(filterParts, "item_id = {:"+name+"}")
			params[name] = itemID
		}
		if len(filterParts) == 0 {
			continue
		}
		records, err := s.app.FindRecordsByFilter(
			"item_child_counts",
			strings.Join(filterParts, " || "),
			"",
			0,
			0,
			params,
		)
		if err != nil {
			return nil, err
		}
		for _, record := range records {
			recordsByItemID[record.GetString("item_id")] = record
		}
	}
	return recordsByItemID, nil
}

func (s *Store) ListPlaybackStates(ctx context.Context, gatewayUserID string, filter gateway.PlaybackStateFilter) ([]gateway.PlaybackState, error) {
	records, err := s.app.FindRecordsByFilter(
		"user_item_data",
		"gateway_user = {:gatewayUserID}",
		"-updated",
		0,
		0,
		dbx.Params{"gatewayUserID": gatewayUserID},
	)
	if err != nil {
		return nil, err
	}
	states := make([]gateway.PlaybackState, 0, len(records))
	for _, record := range records {
		state := playbackStateFromRecord(record)
		if !filter.IncludeOrphaned && state.OrphanedAt != nil {
			continue
		}
		if filter.Played != nil && state.Played != *filter.Played {
			continue
		}
		if filter.Favorite != nil && state.IsFavorite != *filter.Favorite {
			continue
		}
		if filter.Resumable != nil {
			resumable := state.IsResumable()
			if resumable != *filter.Resumable {
				continue
			}
		}
		if filter.SeriesID != "" && state.SeriesID != filter.SeriesID {
			continue
		}
		if filter.SeasonID != "" && state.SeasonID != filter.SeasonID {
			continue
		}
		states = append(states, *state)
	}
	return states, nil
}

func (s *Store) UpdatePlaybackState(ctx context.Context, gatewayUserID, itemID string, update func(*gateway.PlaybackState)) (*gateway.PlaybackState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var record *core.Record
	err := s.app.RunInTransaction(func(tx core.App) error {
		var err error
		record, err = tx.FindFirstRecordByFilter("user_item_data", "gateway_user = {:u} && item_id = {:id}", dbx.Params{"u": gatewayUserID, "id": itemID})
		if errors.Is(err, sql.ErrNoRows) {
			record, err = newPlaybackRecord(tx, gatewayUserID, itemID)
		}
		if err != nil {
			return err
		}
		state := playbackStateFromRecord(record)
		update(state)
		return savePlaybackRecord(ctx, tx, record, state)
	})
	if err != nil {
		return nil, err
	}
	return playbackStateFromRecord(record), nil
}

func savePlaybackRecord(ctx context.Context, app core.App, record *core.Record, state *gateway.PlaybackState) error {
	state.BoundDisplayNames(gateway.PlaybackState{ItemName: record.GetString("item_name"), SeriesName: record.GetString("series_name")})
	record.Set("synthetic_user_id", state.SyntheticUserID)
	record.Set("item_name", state.ItemName)
	record.Set("item_type", state.ItemType)
	record.Set("series_id", state.SeriesID)
	record.Set("series_name", state.SeriesName)
	record.Set("season_id", state.SeasonID)
	record.Set("index_number", state.IndexNumber)
	record.Set("parent_index_number", state.ParentIndexNumber)
	record.Set("run_time_ticks", state.RunTimeTicks)
	record.Set("played", state.Played)
	record.Set("playback_position_ticks", state.PlaybackPositionTicks)
	if state.PlayedPercentage != nil {
		record.Set("played_percentage", *state.PlayedPercentage)
		record.Set("played_percentage_set", true)
	} else if record.GetBool("played_percentage_set") {
		record.Set("played_percentage", nil)
		record.Set("played_percentage_set", false)
	}
	if state.LastPlayedDate != nil {
		record.Set("last_played_date", *state.LastPlayedDate)
	} else {
		record.Set("last_played_date", nil)
	}
	record.Set("play_count", state.PlayCount)
	record.Set("is_favorite", state.IsFavorite)
	if state.Likes != nil {
		record.Set("likes", *state.Likes)
		record.Set("likes_set", true)
	} else if record.GetBool("likes_set") {
		record.Set("likes", false)
		record.Set("likes_set", false)
	}
	record.Set("hide_from_resume", state.HideFromResume)
	record.Set("fingerprint", state.Fingerprint)
	if state.OrphanedAt != nil {
		record.Set("orphaned_at", *state.OrphanedAt)
	} else {
		record.Set("orphaned_at", nil)
	}
	if state.LastSeenAt != nil {
		record.Set("last_seen_at", *state.LastSeenAt)
	} else {
		record.Set("last_seen_at", nil)
	}
	updatedAt, _ := types.ParseDateTime(state.UpdatedAt.UTC().Truncate(time.Millisecond))
	record.SetRaw("updated", updatedAt)
	return upsertPersonalRecord(ctx, app, record, "gateway_user", "item_id")
}

func playbackResolutionParams(state gateway.PlaybackState) dbx.Params {
	// PocketBase date columns are TEXT DEFAULT '' NOT NULL; empty string clears the value.
	orphanedAt := ""
	if state.OrphanedAt != nil {
		orphanedAt = state.OrphanedAt.UTC().Truncate(time.Millisecond).Format(types.DefaultDateLayout)
	}
	lastSeenAt := ""
	if state.LastSeenAt != nil {
		lastSeenAt = state.LastSeenAt.UTC().Truncate(time.Millisecond).Format(types.DefaultDateLayout)
	}
	return dbx.Params{
		"gatewayUserID":     state.GatewayUserID,
		"itemID":            state.ItemID,
		"syntheticUserID":   state.SyntheticUserID,
		"itemName":          state.ItemName,
		"itemType":          state.ItemType,
		"seriesID":          state.SeriesID,
		"seriesName":        state.SeriesName,
		"seasonID":          state.SeasonID,
		"indexNumber":       state.IndexNumber,
		"parentIndexNumber": state.ParentIndexNumber,
		"runTimeTicks":      state.RunTimeTicks,
		"fingerprint":       state.Fingerprint,
		"orphanedAt":        orphanedAt,
		"lastSeenAt":        lastSeenAt,
	}
}

func (s *Store) updatePlaybackResolution(ctx context.Context, params dbx.Params) error {
	_, err := s.app.DB().NewQuery(`UPDATE user_item_data
		SET synthetic_user_id = {:syntheticUserID},
			item_name = {:itemName},
			item_type = {:itemType},
			series_id = {:seriesID},
			series_name = {:seriesName},
			season_id = {:seasonID},
			index_number = {:indexNumber},
			parent_index_number = {:parentIndexNumber},
			run_time_ticks = {:runTimeTicks},
			fingerprint = {:fingerprint},
			orphaned_at = {:orphanedAt},
			last_seen_at = {:lastSeenAt}
		WHERE gateway_user = {:gatewayUserID} AND item_id = {:itemID}`).
		WithContext(ctx).
		Bind(params).
		Execute()
	return err
}

func newPlaybackRecord(app core.App, gatewayUserID, itemID string) (*core.Record, error) {
	collection, err := app.FindCollectionByNameOrId("user_item_data")
	if err != nil {
		return nil, err
	}
	record := core.NewRecord(collection)
	record.Set("gateway_user", gatewayUserID)
	record.Set("item_id", itemID)
	return record, nil
}

func upsertPersonalRecord(ctx context.Context, app core.App, record *core.Record, keys ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if record.IsNew() {
		record.Id = core.GenerateDefaultRandomId()
		record.SetRaw("created", types.NowDateTime().String())
		if record.GetDateTime("updated").IsZero() {
			record.SetRaw("updated", record.GetRaw("created"))
		}
	}
	params, err := record.IgnoreUnchangedFields(true).DBExport(app)
	if err != nil {
		return err
	}
	for _, key := range keys {
		params[key] = record.GetString(key)
	}
	db := app.NonconcurrentDB()
	var assignments []string
	for _, field := range record.Collection().Fields {
		column := field.GetName()
		if _, changed := params[column]; !changed || column == "id" || column == "gateway_user" {
			continue
		}
		if err := field.ValidateValue(ctx, app, record); err != nil {
			return fmt.Errorf("%s.%s: %w", record.TableName(), column, err)
		}
		if column != "created" && !slices.Contains(keys, column) {
			quoted := db.QuoteSimpleColumnName(column)
			assignments = append(assignments, quoted+" = excluded."+quoted)
		}
	}
	if len(assignments) == 0 {
		return ctx.Err()
	}
	params["gateway_user"] = dbx.NewExp("(SELECT id FROM users WHERE id = {:userID})", dbx.Params{"userID": record.GetString("gateway_user")})
	insert := db.Insert(record.TableName(), params)
	query := insert.SQL() + " ON CONFLICT (" + strings.Join(keys, ", ") + ") DO UPDATE SET " + strings.Join(assignments, ", ") + " RETURNING id"
	return db.NewQuery(query).WithContext(ctx).Bind(insert.Params()).Row(&record.Id)
}

func isUniqueConstraintError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint failed") ||
		strings.Contains(msg, "value must be unique") ||
		(strings.Contains(msg, "constraint failed") && strings.Contains(msg, "unique"))
}

func (s *Store) FindDisplayPreference(ctx context.Context, gatewayUserID, preferenceID, client string) (*gateway.DisplayPreference, error) {
	records, err := s.app.FindRecordsByFilter(
		"display_preferences",
		"gateway_user = {:gatewayUserID} && preference_id = {:preferenceID} && client = {:client}",
		"",
		1,
		0,
		dbx.Params{"gatewayUserID": gatewayUserID, "preferenceID": preferenceID, "client": client},
	)
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, gateway.ErrNotFound
	}
	return displayPreferenceFromRecord(records[0]), nil
}

func (s *Store) SaveDisplayPreference(ctx context.Context, preference gateway.DisplayPreference) error {
	collection, err := s.app.FindCollectionByNameOrId("display_preferences")
	if err != nil {
		return err
	}
	record := core.NewRecord(collection)
	record.Set("gateway_user", preference.GatewayUserID)
	record.Set("preference_id", preference.PreferenceID)
	record.Set("client", preference.Client)
	record.Set("synthetic_user_id", preference.SyntheticUserID)
	record.Set("payload_json", preference.PayloadJSON)
	return upsertPersonalRecord(ctx, s.app, record, "gateway_user", "preference_id", "client")
}

func stringSet(values []string) map[string]bool {
	set := map[string]bool{}
	for _, value := range values {
		if value != "" {
			set[value] = true
		}
	}
	return set
}

func (s *Store) SaveSession(ctx context.Context, session *gateway.Session, authFingerprint string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	collection, err := s.app.FindCollectionByNameOrId("gateway_sessions")
	if err != nil {
		return err
	}
	record := core.NewRecord(collection)
	record.Set("gateway_token_hash", session.GatewayTokenHash)
	record.Set("gateway_user", session.GatewayUserID)
	record.Set("gateway_username", session.GatewayUsername)
	record.Set("synthetic_user_id", session.SyntheticUserID)
	record.Set("client", session.Client)
	record.Set("device", session.Device)
	record.Set("device_id", session.DeviceID)
	record.Set("version", session.Version)
	record.Set("remote_ip", session.RemoteIP)
	record.Set("expires_at", session.ExpiresAt)
	return s.app.RunInTransaction(func(txApp core.App) error {
		var tokenKey string
		err := txApp.DB().Select("tokenKey").From("users").
			Where(dbx.HashExp{"id": session.GatewayUserID, "enabled": true}).
			WithContext(ctx).Row(&tokenKey)
		if errors.Is(err, sql.ErrNoRows) {
			return gateway.ErrInvalidCredentials
		}
		if err != nil {
			return err
		}
		if tokenKey == "" || gateway.HashToken(tokenKey) != authFingerprint {
			return gateway.ErrInvalidCredentials
		}
		if err := txApp.SaveWithContext(ctx, record); err != nil {
			return err
		}
		return ctx.Err()
	})
}

func (s *Store) SessionTokenExists(ctx context.Context, tokenHash string) (bool, error) {
	// Resolve the collection first so a missing/broken schema is an operational
	// error rather than a false "not found".
	if _, err := s.app.FindCollectionByNameOrId("gateway_sessions"); err != nil {
		return false, err
	}
	_, err := s.app.FindFirstRecordByData("gateway_sessions", "gateway_token_hash", tokenHash)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (s *Store) FindSessionByTokenHash(ctx context.Context, tokenHash string) (*gateway.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	collection, err := s.app.FindCachedCollectionByNameOrId("gateway_sessions")
	if err != nil {
		return nil, err
	}
	record := &core.Record{}
	err = s.app.RecordQuery(collection).
		InnerJoin("users", dbx.NewExp("users.id = gateway_sessions.gateway_user")).
		Where(dbx.HashExp{"gateway_sessions.gateway_token_hash": tokenHash, "users.enabled": true}).
		Limit(1).WithContext(ctx).One(record)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, gateway.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	createdAt := record.GetDateTime("created").Time()
	expiresAt := record.GetDateTime("expires_at").Time()
	var revokedAt *time.Time
	if !record.GetDateTime("revoked_at").IsZero() {
		t := record.GetDateTime("revoked_at").Time()
		revokedAt = &t
	}
	return &gateway.Session{
		GatewayTokenHash: record.GetString("gateway_token_hash"),
		GatewayUserID:    record.GetString("gateway_user"),
		GatewayUsername:  record.GetString("gateway_username"),
		SyntheticUserID:  record.GetString("synthetic_user_id"),
		Client:           record.GetString("client"),
		Device:           record.GetString("device"),
		DeviceID:         record.GetString("device_id"),
		Version:          record.GetString("version"),
		RemoteIP:         record.GetString("remote_ip"),
		CreatedAt:        createdAt,
		ExpiresAt:        expiresAt,
		RevokedAt:        revokedAt,
	}, nil
}

func (s *Store) RevokeSession(ctx context.Context, tokenHash string) error {
	record, err := s.app.FindFirstRecordByData("gateway_sessions", "gateway_token_hash", tokenHash)
	if err != nil {
		return gateway.ErrNotFound
	}
	record.Set("revoked_at", time.Now().UTC())
	return s.app.Save(record)
}

func (s *Store) enabledPathPolicies() ([]gateway.PathPolicy, error) {
	records, err := s.app.FindRecordsByFilter("path_policies", "enabled = true", "", 0, 0)
	if err != nil {
		return nil, err
	}
	policies := make([]gateway.PathPolicy, 0, len(records))
	for _, record := range records {
		policies = append(policies, gateway.PathPolicy{
			ID:       record.Id,
			Method:   record.GetString("method"),
			Path:     record.GetString("path"),
			Action:   record.GetString("action"),
			Reason:   record.GetString("reason"),
			Priority: record.GetInt("priority"),
			Enabled:  record.GetBool("enabled"),
		})
	}
	return policies, nil
}

func playbackStateFromRecord(record *core.Record) *gateway.PlaybackState {
	updatedAt := record.GetDateTime("updated").Time()
	var percentage *float64
	if record.GetBool("played_percentage_set") {
		v := record.GetFloat("played_percentage")
		percentage = &v
	}
	var lastPlayedDate *time.Time
	if !record.GetDateTime("last_played_date").IsZero() {
		t := record.GetDateTime("last_played_date").Time()
		lastPlayedDate = &t
	}
	var likes *bool
	if record.GetBool("likes_set") {
		v := record.GetBool("likes")
		likes = &v
	}
	var orphanedAt *time.Time
	if !record.GetDateTime("orphaned_at").IsZero() {
		t := record.GetDateTime("orphaned_at").Time()
		orphanedAt = &t
	}
	var lastSeenAt *time.Time
	if !record.GetDateTime("last_seen_at").IsZero() {
		t := record.GetDateTime("last_seen_at").Time()
		lastSeenAt = &t
	}
	return &gateway.PlaybackState{
		ID:                    record.Id,
		GatewayUserID:         record.GetString("gateway_user"),
		SyntheticUserID:       record.GetString("synthetic_user_id"),
		ItemID:                record.GetString("item_id"),
		ItemName:              record.GetString("item_name"),
		ItemType:              record.GetString("item_type"),
		SeriesID:              record.GetString("series_id"),
		SeriesName:            record.GetString("series_name"),
		SeasonID:              record.GetString("season_id"),
		IndexNumber:           record.GetInt("index_number"),
		ParentIndexNumber:     record.GetInt("parent_index_number"),
		RunTimeTicks:          record.GetInt64("run_time_ticks"),
		PlaybackPositionTicks: record.GetInt64("playback_position_ticks"),
		Played:                record.GetBool("played"),
		PlayedPercentage:      percentage,
		LastPlayedDate:        lastPlayedDate,
		PlayCount:             record.GetInt("play_count"),
		IsFavorite:            record.GetBool("is_favorite"),
		Likes:                 likes,
		HideFromResume:        record.GetBool("hide_from_resume"),
		Fingerprint:           record.GetString("fingerprint"),
		OrphanedAt:            orphanedAt,
		LastSeenAt:            lastSeenAt,
		UpdatedAt:             updatedAt,
	}
}

func displayPreferenceFromRecord(record *core.Record) *gateway.DisplayPreference {
	return &gateway.DisplayPreference{
		ID:              record.Id,
		GatewayUserID:   record.GetString("gateway_user"),
		SyntheticUserID: record.GetString("synthetic_user_id"),
		PreferenceID:    record.GetString("preference_id"),
		Client:          record.GetString("client"),
		PayloadJSON:     record.GetString("payload_json"),
		UpdatedAt:       record.GetDateTime("updated").Time(),
	}
}

func itemChildCountFromRecord(record *core.Record) gateway.ItemChildCount {
	return gateway.ItemChildCount{
		ItemID:     record.GetString("item_id"),
		ChildCount: record.GetInt("child_count"),
		UpdatedAt:  record.GetDateTime("updated").Time(),
	}
}

func userFromRecord(record *core.Record) *gateway.GatewayUser {
	return &gateway.GatewayUser{
		ID:              record.Id,
		Username:        record.GetString("username"),
		SyntheticUserID: record.GetString("synthetic_user_id"),
		Enabled:         record.GetBool("enabled"),
	}
}
