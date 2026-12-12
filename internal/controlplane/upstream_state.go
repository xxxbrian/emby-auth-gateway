package controlplane

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

const (
	DefaultUpstreamKey = "default"
	PrimaryEndpointKey = "primary"
	UpstreamSources    = "upstream_sources"
	UpstreamEndpoints  = "upstream_endpoints"
)

// UpstreamState is a snapshot of singleton upstream configuration.
type UpstreamState struct {
	Source       *core.Record
	Endpoints    []*core.Record
	AllEndpoints []*core.Record
	Fingerprint  string
}

// LoadUpstreamState loads the default upstream source and related endpoints.
func LoadUpstreamState(app core.App) (UpstreamState, error) {
	state := UpstreamState{}
	source, err := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	if err == nil {
		state.Source = source
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return state, err
	}
	endpoints, err := app.FindRecordsByFilter(UpstreamEndpoints, "", "id", 0, 0, nil)
	if err != nil {
		return state, err
	}
	state.AllEndpoints = endpoints
	state.Endpoints = endpoints
	if state.Source == nil && len(endpoints) > 0 {
		return state, fmt.Errorf("refusing setup: orphan upstream endpoint rows exist")
	}
	if state.Source != nil {
		state.Endpoints, err = app.FindRecordsByFilter(UpstreamEndpoints, "source = {:source}", "id", 0, 0, dbx.Params{"source": state.Source.Id})
		if err != nil {
			return state, err
		}
	}
	state.Fingerprint = upstreamFingerprint(state)
	return state, nil
}

func upstreamFingerprint(state UpstreamState) string {
	type sourceSnapshot struct {
		ID, Key, ServerID, ServerName, ServerVersion, VersionCheckedAt, BackendUsername, BackendPassword, BackendUserID, BackendToken, AuthGenerationID, TokenUpdatedAt, LastLoginAt, LastLoginError, UserAgent, Client, Device, DeviceID, Version, Updated string
	}
	type endpointSnapshot struct {
		ID, Source, Key, BaseURL, Updated string
		Enabled, Default                  bool
	}
	type snapshot struct {
		Source    *sourceSnapshot
		Endpoints []endpointSnapshot
	}
	s := snapshot{}
	if source := state.Source; source != nil {
		s.Source = &sourceSnapshot{
			ID: source.Id, Key: source.GetString("key"), ServerID: source.GetString("server_id"),
			ServerName: source.GetString("server_name"), ServerVersion: source.GetString("server_version"),
			VersionCheckedAt: source.GetDateTime("version_checked_at").String(),
			BackendUsername:  source.GetString("backend_username"), BackendPassword: source.GetString("backend_password"),
			BackendUserID: source.GetString("backend_user_id"), BackendToken: source.GetString("backend_token"),
			AuthGenerationID: source.GetString("auth_generation_id"), TokenUpdatedAt: source.GetDateTime("token_updated_at").String(),
			LastLoginAt: source.GetDateTime("last_login_at").String(), LastLoginError: source.GetString("last_login_error"),
			UserAgent: source.GetString("backend_user_agent"), Client: source.GetString("backend_authorization_client"),
			Device: source.GetString("backend_authorization_device"), DeviceID: source.GetString("backend_authorization_device_id"),
			Version: source.GetString("backend_authorization_version"), Updated: source.GetDateTime("updated").String(),
		}
	}
	for _, endpoint := range state.AllEndpoints {
		s.Endpoints = append(s.Endpoints, endpointSnapshot{
			ID: endpoint.Id, Source: endpoint.GetString("source"), Key: endpoint.GetString("key"),
			BaseURL: endpoint.GetString("base_url"), Updated: endpoint.GetDateTime("updated").String(),
			Enabled: endpoint.GetBool("enabled"), Default: endpoint.GetBool("is_default"),
		})
	}
	sort.Slice(s.Endpoints, func(i, j int) bool { return s.Endpoints[i].ID < s.Endpoints[j].ID })
	data, _ := json.Marshal(s)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// defaultEndpointRecord returns the source's single enabled default endpoint.
func defaultEndpointRecord(endpoints []*core.Record) (*core.Record, error) {
	var found *core.Record
	for _, endpoint := range endpoints {
		if endpoint.GetBool("is_default") {
			if found != nil {
				return nil, fmt.Errorf("refusing setup: source has multiple default endpoints")
			}
			found = endpoint
		}
	}
	if found == nil {
		return nil, fmt.Errorf("refusing setup: source has no default endpoint")
	}
	if !found.GetBool("enabled") {
		return nil, fmt.Errorf("refusing setup: default endpoint is disabled")
	}
	return found, nil
}

func rejectEndpointCollision(app core.App, baseURL, replacingID string) error {
	records, err := app.FindRecordsByFilter(UpstreamEndpoints, "base_url = {:url}", "", 0, 0, dbx.Params{"url": baseURL})
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.Id != replacingID {
			return fmt.Errorf("%w: target URL is owned by another endpoint", ErrEndpointInvalid)
		}
	}
	return nil
}
