package gateway

import (
	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/pathpolicy"
	"github.com/xxxbrian/emby-auth-gateway/internal/routepolicy"
)

// Transitional test-only bindings keeping unmigrated package-internal gateway tests
// buildable during the core handoff. Delete this file after migrating the remaining
// internal/gateway/*_test.go callers directly to internal/domain, pathpolicy, and routepolicy.
type (
	UpstreamSource           = domain.UpstreamSource
	UpstreamEndpoint         = domain.UpstreamEndpoint
	UpstreamEndpoints        = domain.UpstreamEndpoints
	UpstreamRuntime          = domain.UpstreamRuntime
	UpstreamAuthUpdate       = domain.UpstreamAuthUpdate
	UpstreamServerInfoUpdate = domain.UpstreamServerInfoUpdate
	BackendClientIdentity    = domain.BackendClientIdentity
	AuthHeader               = domain.AuthHeader
	AuditLog                 = domain.AuditLog
	PlaybackState            = domain.PlaybackState
	PlaybackStateFilter      = domain.PlaybackStateFilter
	PlaybackAggregate        = domain.PlaybackAggregate
	PlaybackAggregates       = domain.PlaybackAggregates
	ItemChildCount           = domain.ItemChildCount
	DisplayPreference        = domain.DisplayPreference
	GatewayUser              = domain.GatewayUser
	Session                  = domain.Session
	PathPolicy               = pathpolicy.Policy
	PathPolicyDecision       = pathpolicy.Decision
	RouteRule                = routepolicy.Rule
)

const (
	upstreamSourceIDMaxLength      = 15
	UpstreamServerIDMaxLength      = domain.UpstreamServerIDMaxLength
	UpstreamServerNameMaxLength    = domain.UpstreamServerNameMaxLength
	UpstreamServerVersionMaxLength = domain.UpstreamServerVersionMaxLength
)

var (
	DefaultBackendClientIdentity     = domain.DefaultBackendClientIdentity
	ValidateUpstreamServerInfoUpdate = domain.ValidateUpstreamServerInfoUpdate
	ParseEmbyAuthHeader              = domain.ParseEmbyAuthHeader
	AddPlaybackAggregate             = domain.AddPlaybackAggregate
	ErrInvalidCredentials            = domain.ErrInvalidCredentials
	ErrNotFound                      = domain.ErrNotFound
	ErrBadRequest                    = domain.ErrBadRequest
	ErrUpstreamNotFound              = domain.ErrUpstreamNotFound
	ErrInvalidUpstreamTopology       = domain.ErrInvalidUpstreamTopology
	ErrUpstreamAuthConflict          = domain.ErrUpstreamAuthConflict
	ErrUpstreamServerInfoConflict    = domain.ErrUpstreamServerInfoConflict
	ErrStoreUnavailable              = domain.ErrStoreUnavailable
)
