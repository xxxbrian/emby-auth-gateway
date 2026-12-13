// Package adminquery provides bounded admin read queries against core.App.
package adminquery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/controlplane"
)

const (
	DefaultConcurrency = 4
	MaxListLimit       = 500
	MaxAuditLimit      = 100
	MaxAuditWindow     = 24 * time.Hour
	QueryTimeout       = 2 * time.Second
)

// Querier runs bounded admin reads.
type Querier struct {
	app core.App
	sem chan struct{}
	now func() time.Time
}

// New creates a Querier with max concurrent queries.
func New(app core.App, maxConcurrent int) *Querier {
	if maxConcurrent <= 0 {
		maxConcurrent = DefaultConcurrency
	}
	return &Querier{
		app: app,
		sem: make(chan struct{}, maxConcurrent),
		now: func() time.Time { return time.Now().UTC() },
	}
}

// beginRead gives queueing and all statements in one read a single deadline.
func (q *Querier) beginRead(parent context.Context) (context.Context, func(), error) {
	if err := parent.Err(); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(parent, QueryTimeout)
	select {
	case q.sem <- struct{}{}:
		return ctx, func() {
			cancel()
			<-q.sem
		}, nil
	case <-ctx.Done():
		cancel()
		return nil, nil, ctx.Err()
	}
}

// UserDTO is a gateway user without secrets.
type UserDTO struct {
	ID              string    `json:"id"`
	Username        string    `json:"username"`
	Email           string    `json:"email,omitempty"`
	SyntheticUserID string    `json:"synthetic_user_id"`
	Enabled         bool      `json:"enabled"`
	Created         time.Time `json:"created,omitzero"`
	Updated         time.Time `json:"updated,omitzero"`
}

// SessionDTO is a gateway session row.
type SessionDTO struct {
	ID              string     `json:"id"`
	GatewayUserID   string     `json:"gateway_user_id"`
	GatewayUsername string     `json:"gateway_username,omitempty"`
	SyntheticUserID string     `json:"synthetic_user_id,omitempty"`
	Client          string     `json:"client,omitempty"`
	Device          string     `json:"device,omitempty"`
	DeviceID        string     `json:"device_id,omitempty"`
	Version         string     `json:"version,omitempty"`
	RemoteIP        string     `json:"remote_ip,omitempty"`
	ExpiresAt       time.Time  `json:"expires_at"`
	RevokedAt       *time.Time `json:"revoked_at,omitzero"`
	Created         time.Time  `json:"created,omitzero"`
	Active          bool       `json:"active"`
}

// AuditDTO is a redacted audit log row.
type AuditDTO struct {
	ID                string    `json:"id"`
	GatewayUserID     string    `json:"gateway_user_id,omitempty"`
	SyntheticUserID   string    `json:"synthetic_user_id,omitempty"`
	Event             string    `json:"event"`
	Message           string    `json:"message,omitempty"`
	Method            string    `json:"method,omitempty"`
	Path              string    `json:"path,omitempty"`
	Status            int       `json:"status,omitempty"`
	RemoteIP          string    `json:"remote_ip,omitempty"`
	Created           time.Time `json:"created"`
	ErrorKind         string    `json:"error_kind,omitempty"`
	Direction         string    `json:"direction,omitempty"`
	BytesTransferred  int64     `json:"bytes_transferred,omitempty"`
	DurationMS        int64     `json:"duration_ms,omitempty"`
	UpstreamStatus    int       `json:"upstream_status,omitempty"`
	ResponseCommitted bool      `json:"response_committed"`
	IsError           bool      `json:"is_error"`
	Severity          string    `json:"severity"`
}

// UpstreamDTO is a redacted upstream configuration view.
type UpstreamDTO struct {
	Configured                  bool       `json:"configured"`
	Key                         string     `json:"key,omitempty"`
	ServerID                    string     `json:"server_id,omitempty"`
	ServerName                  string     `json:"server_name,omitempty"`
	ServerVersion               string     `json:"server_version,omitempty"`
	VersionCheckedAt            *time.Time `json:"version_checked_at,omitzero"`
	BackendUsername             string     `json:"backend_username,omitempty"`
	PasswordSet                 bool       `json:"password_set"`
	TokenSet                    bool       `json:"token_set"`
	BackendUserID               string     `json:"backend_user_id,omitempty"`
	TokenUpdatedAt              *time.Time `json:"token_updated_at,omitzero"`
	LastLoginAt                 *time.Time `json:"last_login_at,omitzero"`
	LastLoginError              string     `json:"last_login_error,omitempty"`
	BackendUserAgent            string     `json:"backend_user_agent,omitempty"`
	BackendAuthorizationClient  string     `json:"backend_authorization_client,omitempty"`
	BackendAuthorizationDevice  string     `json:"backend_authorization_device,omitempty"`
	BackendAuthorizationVersion string     `json:"backend_authorization_version,omitempty"`
	// Device ID is operational identity, not a secret token.
	BackendAuthorizationDeviceID string `json:"backend_authorization_device_id,omitempty"`
	AuthGenerationSet            bool   `json:"auth_generation_set"`
	BaseURL                      string `json:"base_url,omitempty"`
	EndpointKey                  string `json:"endpoint_key,omitempty"`
	EndpointActive               bool   `json:"endpoint_active,omitempty"`
}

// GetUser returns one gateway user by id.
func (q *Querier) GetUser(ctx context.Context, id string) (UserDTO, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return UserDTO{}, invalidQuery("user id is required")
	}
	return q.getUser(ctx, dbx.HashExp{"id": id})
}

func (q *Querier) GetUserByUsername(ctx context.Context, username string) (UserDTO, error) {
	return q.getUser(ctx, dbx.HashExp{"username": strings.TrimSpace(username)})
}

func (q *Querier) getUser(ctx context.Context, match dbx.HashExp) (UserDTO, error) {
	ctx, release, err := q.beginRead(ctx)
	if err != nil {
		return UserDTO{}, err
	}
	defer release()
	r := &core.Record{}
	err = q.app.RecordQuery("users").WithContext(ctx).AndWhere(match).Limit(1).One(r)
	if errors.Is(err, sql.ErrNoRows) {
		return UserDTO{}, ErrRecordNotFound
	}
	if err != nil {
		return UserDTO{}, err
	}
	return userFromRecord(r), nil
}

// ListPolicies returns path policies.
func (q *Querier) ListPolicies(ctx context.Context) ([]controlplane.PolicyDTO, error) {
	ctx, release, err := q.beginRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	policies, err := controlplane.ListPolicies(ctx, q.app)
	if err != nil {
		return nil, err
	}
	return controlplane.NewPolicyDTOs(policies), nil
}

func (q *Querier) PreviewPolicy(ctx context.Context, method, path string) (controlplane.PolicyDecisionDTO, error) {
	ctx, release, err := q.beginRead(ctx)
	if err != nil {
		return controlplane.PolicyDecisionDTO{}, err
	}
	defer release()
	decision, err := controlplane.PreviewPolicy(ctx, q.app, method, path)
	if err != nil {
		return controlplane.PolicyDecisionDTO{}, err
	}
	return controlplane.NewPolicyDecisionDTO(decision), nil
}

func (q *Querier) ListEndpoints(ctx context.Context) ([]controlplane.EndpointDTO, error) {
	ctx, release, err := q.beginRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return controlplane.ListEndpoints(ctx, q.app)
}

func (q *Querier) ListRouteRules(ctx context.Context) ([]controlplane.RouteRuleDTO, error) {
	ctx, release, err := q.beginRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return controlplane.ListRouteRules(ctx, q.app)
}

// GetUpstream returns a redacted upstream DTO (never secrets).
func (q *Querier) GetUpstream(ctx context.Context) (UpstreamDTO, error) {
	ctx, release, err := q.beginRead(ctx)
	if err != nil {
		return UpstreamDTO{}, err
	}
	defer release()

	state, err := controlplane.LoadUpstreamStateContext(ctx, q.app)
	if err != nil {
		return UpstreamDTO{}, err
	}
	if state.Source == nil {
		return UpstreamDTO{Configured: false}, nil
	}
	src := state.Source
	dto := UpstreamDTO{
		Configured:                   true,
		Key:                          src.GetString("key"),
		ServerID:                     src.GetString("server_id"),
		ServerName:                   src.GetString("server_name"),
		ServerVersion:                src.GetString("server_version"),
		BackendUsername:              src.GetString("backend_username"),
		PasswordSet:                  src.GetString("backend_password") != "",
		TokenSet:                     src.GetString("backend_token") != "",
		BackendUserID:                src.GetString("backend_user_id"),
		LastLoginError:               src.GetString("last_login_error"),
		BackendUserAgent:             src.GetString("backend_user_agent"),
		BackendAuthorizationClient:   src.GetString("backend_authorization_client"),
		BackendAuthorizationDevice:   src.GetString("backend_authorization_device"),
		BackendAuthorizationVersion:  src.GetString("backend_authorization_version"),
		BackendAuthorizationDeviceID: src.GetString("backend_authorization_device_id"),
		AuthGenerationSet:            src.GetString("auth_generation_id") != "",
	}
	if t := src.GetDateTime("version_checked_at"); !t.IsZero() {
		tt := t.Time().UTC()
		dto.VersionCheckedAt = &tt
	}
	if t := src.GetDateTime("token_updated_at"); !t.IsZero() {
		tt := t.Time().UTC()
		dto.TokenUpdatedAt = &tt
	}
	if t := src.GetDateTime("last_login_at"); !t.IsZero() {
		tt := t.Time().UTC()
		dto.LastLoginAt = &tt
	}
	if defaultEP, err := defaultEndpoint(state.Endpoints); err == nil && defaultEP != nil {
		dto.BaseURL = defaultEP.GetString("base_url")
		dto.EndpointKey = defaultEP.GetString("key")
		dto.EndpointActive = defaultEP.GetBool("enabled")
	}
	return dto, nil
}

func userFromRecord(r *core.Record) UserDTO {
	dto := UserDTO{
		ID:              r.Id,
		Username:        r.GetString("username"),
		Email:           r.Email(),
		SyntheticUserID: r.GetString("synthetic_user_id"),
		Enabled:         r.GetBool("enabled"),
	}
	if t := r.GetDateTime("created"); !t.IsZero() {
		dto.Created = t.Time().UTC()
	}
	if t := r.GetDateTime("updated"); !t.IsZero() {
		dto.Updated = t.Time().UTC()
	}
	return dto
}

func sessionFromRecord(r *core.Record, now time.Time) SessionDTO {
	dto := SessionDTO{
		ID:              r.Id,
		GatewayUserID:   r.GetString("gateway_user"),
		GatewayUsername: r.GetString("gateway_username"),
		SyntheticUserID: r.GetString("synthetic_user_id"),
		Client:          r.GetString("client"),
		Device:          r.GetString("device"),
		DeviceID:        r.GetString("device_id"),
		Version:         r.GetString("version"),
		RemoteIP:        r.GetString("remote_ip"),
	}
	if t := r.GetDateTime("expires_at"); !t.IsZero() {
		dto.ExpiresAt = t.Time().UTC()
	}
	if t := r.GetDateTime("revoked_at"); !t.IsZero() {
		tt := t.Time().UTC()
		dto.RevokedAt = &tt
	}
	if t := r.GetDateTime("created"); !t.IsZero() {
		dto.Created = t.Time().UTC()
	}
	dto.Active = dto.RevokedAt == nil && dto.ExpiresAt.After(now)
	return dto
}

func auditFromRecord(r *core.Record) AuditDTO {
	dto := AuditDTO{
		ID:                r.Id,
		GatewayUserID:     r.GetString("gateway_user"),
		SyntheticUserID:   r.GetString("synthetic_user_id"),
		Event:             r.GetString("event"),
		Message:           r.GetString("message"),
		Method:            r.GetString("method"),
		Path:              r.GetString("path"),
		Status:            r.GetInt("status"),
		RemoteIP:          r.GetString("remote_ip"),
		ErrorKind:         r.GetString("error_kind"),
		Direction:         r.GetString("direction"),
		BytesTransferred:  int64(r.GetInt("bytes_transferred")),
		DurationMS:        int64(r.GetInt("duration_ms")),
		UpstreamStatus:    r.GetInt("upstream_status"),
		ResponseCommitted: r.GetBool("response_committed"),
	}
	if t := r.GetDateTime("created"); !t.IsZero() {
		dto.Created = t.Time().UTC()
	}
	return sanitizeAudit(dto)
}

func defaultEndpoint(endpoints []*core.Record) (*core.Record, error) {
	var defaultEP *core.Record
	for _, ep := range endpoints {
		if ep.GetBool("is_default") {
			if defaultEP != nil {
				return nil, fmt.Errorf("multiple default endpoints")
			}
			defaultEP = ep
		}
	}
	return defaultEP, nil
}
