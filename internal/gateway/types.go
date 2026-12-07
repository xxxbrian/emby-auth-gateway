package gateway

import (
	"context"
	"net/http"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
	"github.com/xxxbrian/emby-auth-gateway/internal/observe"
	"github.com/xxxbrian/emby-auth-gateway/internal/pathpolicy"
	"github.com/xxxbrian/emby-auth-gateway/internal/routepolicy"
	"github.com/xxxbrian/emby-auth-gateway/internal/subtitles"
	"github.com/xxxbrian/emby-auth-gateway/internal/telemetry"
	"github.com/xxxbrian/emby-auth-gateway/internal/transcode"
	"github.com/xxxbrian/emby-auth-gateway/internal/webcontext"
)

type Config struct {
	PublicBaseURL            string
	GatewayBasePath          string
	GatewayServerID          string
	HTTPClient               *http.Client
	MinResumePct             float64
	MaxResumePct             float64
	MinResumeDurationSeconds float64
	Emitter                  *observe.Emitter                   // optional; nil = no-op
	Meter                    TrafficMeter                       // optional live bandwidth meter; nil = no-op
	MediaBuffer              *MediaBuffer                       // optional; nil preserves synchronous media copying
	MediaBufferLive          *telemetry.MediaBufferLiveRegistry // optional live observation; nil disables observation
	Transcoder               *transcode.Manager                 // optional local audio conversion
	Subtitles                *subtitles.Manager                 // optional Web-only subtitle recovery
	WebContext               *webcontext.Manager                // proof of entry through the local Web surface
	WebSubtitlesEnabled      bool                               // preserves Web filtering if optional runtime startup fails
	// TrustedProxy supplies current request origin and client IP trust settings.
	// A nil function or empty header list uses the direct connection.
	TrustedProxy func() TrustedProxy
}

// UpstreamStore reads and updates singleton upstream topology, auth, and server metadata.
type UpstreamStore interface {
	LoadDefaultUpstreamRuntime(ctx context.Context) (*domain.UpstreamRuntime, error)
	CompareAndSwapUpstreamAuth(ctx context.Context, update domain.UpstreamAuthUpdate) error
	RecordUpstreamAuthFailure(ctx context.Context, expected *domain.UpstreamRuntime, attemptedAt time.Time, message string) error
	UpdateUpstreamServerInfo(ctx context.Context, update domain.UpstreamServerInfoUpdate) error
}

// AuthStore authenticates gateway users and manages gateway client sessions.
type AuthStore interface {
	AuthenticateGatewayUser(ctx context.Context, username, password string) (*domain.GatewayUser, error)
	FindGatewayUserByUsername(ctx context.Context, username string) (*domain.GatewayUser, error)
	ListPublicUsers(ctx context.Context) ([]domain.GatewayUser, error)
	SaveSession(ctx context.Context, session *domain.Session, authFingerprint string) error
	FindSessionByTokenHash(ctx context.Context, tokenHash string) (*domain.Session, error)
	// SessionTokenExists reports whether any session row exists for tokenHash
	// (active, revoked, or expired) without hydrating account/session details.
	// false,nil means not found; non-nil error is an operational/store failure.
	SessionTokenExists(ctx context.Context, tokenHash string) (bool, error)
	RevokeSession(ctx context.Context, tokenHash string) error
}

// PolicyStore evaluates request path policies and loads enabled routing rules.
type PolicyStore interface {
	CheckPathPolicy(ctx context.Context, method, relativePath string) (pathpolicy.Decision, error)
	// ListRouteRules returns enabled upstream routing rules for request-level
	// endpoint selection (method/path/transport -> endpoint key).
	ListRouteRules(ctx context.Context) ([]routepolicy.Rule, error)
}

type childCountStore interface {
	ListItemChildCounts(ctx context.Context, itemIDs []string) (map[string]domain.ItemChildCount, error)
	// SaveItemChildCounts upserts many child-count rows. Invalid entries (empty id or count<=0) are skipped.
	// Unchanged counts retain their timestamps.
	SaveItemChildCounts(ctx context.Context, counts []domain.ItemChildCount) error
}

// PersonalStore persists gateway-local playback state, aggregates, child counts, and display preferences.
type PersonalStore interface {
	childCountStore
	FindPlaybackState(ctx context.Context, gatewayUserID, itemID string) (*domain.PlaybackState, error)
	ListPlaybackStatesByItemIDs(ctx context.Context, gatewayUserID string, itemIDs []string) (map[string]*domain.PlaybackState, error)
	// UpdatePlaybackResolutions resolves existing rows against current state and writes only identity metadata.
	UpdatePlaybackResolutions(ctx context.Context, gatewayUserID string, itemIDs []string, resolve func(*domain.PlaybackState)) error
	SetEpisodesPlayed(ctx context.Context, gatewayUserID string, itemIDs []string, played bool, resolve func(*domain.PlaybackState) error) error
	ListPlaybackAggregates(ctx context.Context, gatewayUserID string, seriesIDs, seasonIDs []string) (domain.PlaybackAggregates, error)
	ListPlaybackStates(ctx context.Context, gatewayUserID string, filter domain.PlaybackStateFilter) ([]domain.PlaybackState, error)
	// UpdatePlaybackState writes only the changes from an I/O-free mutation of current state.
	UpdatePlaybackState(ctx context.Context, gatewayUserID, itemID string, update func(*domain.PlaybackState)) (*domain.PlaybackState, error)
	FindDisplayPreference(ctx context.Context, gatewayUserID, preferenceID, client string) (*domain.DisplayPreference, error)
	SaveDisplayPreference(ctx context.Context, preference domain.DisplayPreference) error
}

// AuditStore appends gateway audit log entries.
type AuditStore interface {
	RecordAudit(ctx context.Context, entry domain.AuditLog) error
}

// Store is the full persistence bundle wired by cmd/gateway into NewServer.
// Gateway subsystems depend on the narrower consumer interfaces above.
type Store interface {
	UpstreamStore
	AuthStore
	PolicyStore
	PersonalStore
	AuditStore
}
