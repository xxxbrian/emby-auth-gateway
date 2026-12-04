package gateway

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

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

type Store interface {
	LoadDefaultUpstreamRuntime(ctx context.Context) (*UpstreamRuntime, error)
	CompareAndSwapUpstreamAuth(ctx context.Context, update UpstreamAuthUpdate) error
	RecordUpstreamAuthFailure(ctx context.Context, expected *UpstreamRuntime, attemptedAt time.Time, message string) error
	UpdateUpstreamServerInfo(ctx context.Context, update UpstreamServerInfoUpdate) error
	AuthenticateGatewayUser(ctx context.Context, username, password string) (*GatewayUser, error)
	FindGatewayUserByUsername(ctx context.Context, username string) (*GatewayUser, error)
	ListPublicUsers(ctx context.Context) ([]GatewayUser, error)
	FindUserBySyntheticID(ctx context.Context, syntheticID string) (*GatewayUser, error)
	RecordAudit(ctx context.Context, entry AuditLog) error
	CheckPathPolicy(ctx context.Context, method, relativePath string) (PathPolicyDecision, error)
	// ListRouteRules returns enabled upstream routing rules for request-level
	// endpoint selection (method/path/transport -> endpoint key).
	ListRouteRules(ctx context.Context) ([]RouteRule, error)
	RecordPlaybackEvent(ctx context.Context, event PlaybackEvent) error
	FindPlaybackState(ctx context.Context, gatewayUserID, itemID string) (*PlaybackState, error)
	ListPlaybackStatesByItemIDs(ctx context.Context, gatewayUserID string, itemIDs []string) (map[string]*PlaybackState, error)
	SetEpisodesPlayed(ctx context.Context, gatewayUserID string, itemIDs []string, played bool, resolve func(*PlaybackState) error) error
	ListPlaybackAggregates(ctx context.Context, gatewayUserID string, seriesIDs, seasonIDs []string) (PlaybackAggregates, error)
	ListItemChildCounts(ctx context.Context, itemIDs []string) (map[string]ItemChildCount, error)
	SaveItemChildCount(ctx context.Context, count ItemChildCount) error
	// SaveItemChildCounts upserts many child-count rows. Invalid entries (empty id or count<=0) are skipped.
	// Implementations should minimize store round-trips (batch load existing, then save).
	SaveItemChildCounts(ctx context.Context, counts []ItemChildCount) error
	ListPlaybackStates(ctx context.Context, gatewayUserID string, filter PlaybackStateFilter) ([]PlaybackState, error)
	SavePlaybackState(ctx context.Context, state PlaybackState) error
	// SavePlaybackResolution persists metadata/orphan/last-seen fields for an item
	// without overwriting user-data fields (played, position, favorite, likes, hide_from_resume, etc.).
	// Creates a row if missing. Used by item resolution/repair paths.
	SavePlaybackResolution(ctx context.Context, state PlaybackState) error
	FindDisplayPreference(ctx context.Context, gatewayUserID, preferenceID, client string) (*DisplayPreference, error)
	SaveDisplayPreference(ctx context.Context, preference DisplayPreference) error
	SaveSession(ctx context.Context, session *Session, authFingerprint string) error
	FindSessionByTokenHash(ctx context.Context, tokenHash string) (*Session, error)
	// SessionTokenExists reports whether any session row exists for tokenHash
	// (active, revoked, or expired) without hydrating account/session details.
	// false,nil means not found; non-nil error is an operational/store failure.
	SessionTokenExists(ctx context.Context, tokenHash string) (bool, error)
	RevokeSession(ctx context.Context, tokenHash string) error
}

// UpstreamSource is the singleton upstream authentication and identity configuration.
type UpstreamSource struct {
	ID               string
	Key              string
	ServerID         string
	ServerName       string
	ServerVersion    string
	VersionCheckedAt *time.Time
	BackendUsername  string
	BackendPassword  string
	BackendUserID    string
	BackendToken     string
	AuthGenerationID string
	TokenUpdatedAt   *time.Time
	LastLoginAt      *time.Time
	LastLoginError   string
	ClientIdentity   BackendClientIdentity
}

type UpstreamEndpoint struct {
	ID       string
	SourceID string
	Key      string
	BaseURL  string
	Enabled  bool
	Default  bool
	// WebSocketCapable reflects the last admin-plane probe of this endpoint.
	WebSocketCapable    bool
	WebSocketProbedAt   *time.Time
	WebSocketProbeError string
}

// UpstreamEndpoints is the set of endpoints that belong to a source.
type UpstreamEndpoints []UpstreamEndpoint

// Default returns the fallback endpoint, or nil when missing.
func (eps UpstreamEndpoints) Default() *UpstreamEndpoint {
	for i := range eps {
		if eps[i].Default {
			return &eps[i]
		}
	}
	return nil
}

// ByKey returns the endpoint with key, or nil.
func (eps UpstreamEndpoints) ByKey(key string) *UpstreamEndpoint {
	for i := range eps {
		if eps[i].Key == key {
			return &eps[i]
		}
	}
	return nil
}

// Enabled returns endpoints that participate in routing.
func (eps UpstreamEndpoints) Enabled() []UpstreamEndpoint {
	var out []UpstreamEndpoint
	for _, ep := range eps {
		if ep.Enabled {
			out = append(out, ep)
		}
	}
	return out
}

// EnabledByKey returns an enabled endpoint by key, or nil.
func (eps UpstreamEndpoints) EnabledByKey(key string) *UpstreamEndpoint {
	for i := range eps {
		if eps[i].Enabled && eps[i].Key == key {
			return &eps[i]
		}
	}
	return nil
}

type UpstreamRuntime struct {
	Source    UpstreamSource
	Endpoints UpstreamEndpoints
}

// DefaultEndpoint returns the default fallback endpoint of the runtime.
func (r *UpstreamRuntime) DefaultEndpoint() (*UpstreamEndpoint, error) {
	if r == nil {
		return nil, invalidUpstreamTopology("missing runtime")
	}
	ep := r.Endpoints.Default()
	if ep == nil || !ep.Enabled {
		return nil, invalidUpstreamTopology("missing enabled default endpoint")
	}
	return ep, nil
}

// EndpointForKey returns the enabled endpoint with key, or nil.
func (r *UpstreamRuntime) EndpointForKey(key string) *UpstreamEndpoint {
	if r == nil {
		return nil
	}
	return r.Endpoints.EnabledByKey(key)
}

// MatchesAuthConfiguration compares the credentials and endpoint topology used for a login.
func (r *UpstreamRuntime) MatchesAuthConfiguration(expected *UpstreamRuntime) bool {
	source, prior := r.Source, expected.Source
	if source.ID != prior.ID || source.AuthGenerationID != prior.AuthGenerationID || source.ServerID != prior.ServerID ||
		source.BackendUsername != prior.BackendUsername || source.BackendPassword != prior.BackendPassword ||
		source.BackendToken != prior.BackendToken || source.BackendUserID != prior.BackendUserID ||
		source.ClientIdentity != prior.ClientIdentity || len(r.Endpoints) != len(expected.Endpoints) {
		return false
	}
	for _, endpoint := range r.Endpoints {
		prior := expected.Endpoints.ByKey(endpoint.Key)
		if prior == nil || endpoint.ID != prior.ID || endpoint.BaseURL != prior.BaseURL ||
			endpoint.Enabled != prior.Enabled || endpoint.Default != prior.Default {
			return false
		}
	}
	return true
}

type UpstreamAuthUpdate struct {
	SourceID             string
	ExpectedGenerationID string
	ExpectedRuntime      *UpstreamRuntime
	GenerationID         string
	DeviceID             string
	BackendUserID        string
	BackendToken         string
	AuthenticatedAt      time.Time
}

// UpstreamServerInfoUpdate updates metadata observed from the configured
// upstream without allowing its server namespace to change.
type UpstreamServerInfoUpdate struct {
	SourceID      string
	ServerID      string
	ServerName    string
	ServerVersion string
	CheckedAt     time.Time
}

const (
	upstreamSourceIDMaxLength       = 15
	UpstreamServerIDMaxLength       = 255
	UpstreamServerNameMaxLength     = 255
	UpstreamServerVersionMaxLength  = 80
	upstreamAuthGenerationMaxLength = 128
	upstreamDeviceIDMaxLength       = 255
	UpstreamBackendUserIDMaxLength  = 80
)

func ValidateUpstreamRuntime(runtime UpstreamRuntime) error {
	source := runtime.Source
	if strings.TrimSpace(source.ID) == "" || source.Key != "default" || strings.TrimSpace(source.ServerID) == "" || strings.TrimSpace(source.BackendUsername) == "" || source.BackendPassword == "" {
		return invalidUpstreamTopology("missing required source fields")
	}
	identity := source.ClientIdentity
	if strings.TrimSpace(identity.UserAgent) == "" || strings.TrimSpace(identity.Client) == "" || strings.TrimSpace(identity.Device) == "" || strings.TrimSpace(identity.DeviceID) == "" || strings.TrimSpace(identity.Version) == "" {
		return invalidUpstreamTopology("missing client identity fields")
	}
	if source.AuthGenerationID != "" {
		if err := validatePersistedUpstreamAuth(source); err != nil {
			return err
		}
	}
	if err := ValidateUpstreamEndpoints(source.ID, runtime.Endpoints); err != nil {
		return err
	}
	return nil
}

// ValidateUpstreamEndpoints enforces the routing topology contract:
//   - every endpoint must reference the source and be structurally valid;
//   - at least one enabled default endpoint must exist;
//   - unknown-role endpoint keys may exist only when disabled (enabled entries
//     must be resolvable route targets).
func ValidateUpstreamEndpoints(sourceID string, endpoints UpstreamEndpoints) error {
	if len(endpoints) == 0 {
		return invalidUpstreamTopology("no endpoints")
	}
	defaults := 0
	for _, endpoint := range endpoints {
		if err := ValidateUpstreamEndpoint(sourceID, endpoint); err != nil {
			return err
		}
		if endpoint.Default {
			defaults++
		}
	}
	if defaults == 0 {
		return invalidUpstreamTopology("missing default endpoint")
	}
	if defaults > 1 {
		return invalidUpstreamTopology("multiple default endpoints")
	}
	if d := endpoints.Default(); d == nil || !d.Enabled {
		return invalidUpstreamTopology("default endpoint is disabled")
	}
	return nil
}

func ValidateUpstreamEndpoint(sourceID string, endpoint UpstreamEndpoint) error {
	if strings.TrimSpace(endpoint.ID) == "" || endpoint.SourceID != sourceID || strings.TrimSpace(endpoint.Key) == "" {
		return invalidUpstreamTopology("invalid endpoint")
	}
	parsed, err := url.Parse(endpoint.BaseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" {
		return invalidUpstreamTopology("invalid endpoint URL")
	}
	return nil
}

func ValidateUpstreamAuthUpdate(update UpstreamAuthUpdate) error {
	if strings.TrimSpace(update.SourceID) == "" || !validUpstreamGeneration(update.GenerationID) || (update.ExpectedGenerationID != "" && !validUpstreamGeneration(update.ExpectedGenerationID)) || update.GenerationID == update.ExpectedGenerationID || !validUpstreamDeviceID(update.DeviceID) || !validUpstreamBackendUserID(update.BackendUserID) || !validUpstreamToken(update.BackendToken) || update.AuthenticatedAt.IsZero() {
		return fmt.Errorf("%w: invalid upstream authentication update", ErrBadRequest)
	}
	return nil
}

func ValidateUpstreamServerInfoUpdate(update UpstreamServerInfoUpdate) error {
	if !validUpstreamSourceID(update.SourceID) || !validUpstreamServerID(update.ServerID) ||
		!validOptionalUpstreamServerName(update.ServerName) || !validOptionalUpstreamServerVersion(update.ServerVersion) ||
		update.CheckedAt.IsZero() {
		return fmt.Errorf("%w: invalid upstream server info update", ErrBadRequest)
	}
	return nil
}

func validatePersistedUpstreamAuth(source UpstreamSource) error {
	if !validUpstreamGeneration(source.AuthGenerationID) || !validUpstreamDeviceID(source.ClientIdentity.DeviceID) || !validUpstreamBackendUserID(source.BackendUserID) || !validUpstreamToken(source.BackendToken) || source.TokenUpdatedAt == nil || source.TokenUpdatedAt.IsZero() || source.LastLoginAt == nil || source.LastLoginAt.IsZero() {
		return invalidUpstreamTopology("incomplete managed authentication")
	}
	return nil
}

func validUpstreamGeneration(value string) bool {
	return isTrimmed(value) && len(value) <= upstreamAuthGenerationMaxLength
}

func validUpstreamSourceID(value string) bool {
	return isTrimmed(value) && utf8.RuneCountInString(value) <= upstreamSourceIDMaxLength
}

func validUpstreamServerID(value string) bool {
	return isTrimmed(value) && utf8.RuneCountInString(value) <= UpstreamServerIDMaxLength
}

func validOptionalUpstreamServerName(value string) bool {
	return value == "" || (isTrimmed(value) && utf8.RuneCountInString(value) <= UpstreamServerNameMaxLength)
}

func validOptionalUpstreamServerVersion(value string) bool {
	return value == "" || (isTrimmed(value) && utf8.RuneCountInString(value) <= UpstreamServerVersionMaxLength)
}

func validUpstreamDeviceID(value string) bool {
	return isTrimmed(value) && len(value) <= upstreamDeviceIDMaxLength
}

func validUpstreamBackendUserID(value string) bool {
	return isTrimmed(value) && len(value) <= UpstreamBackendUserIDMaxLength
}

func validUpstreamToken(value string) bool {
	return isTrimmed(value)
}

func isTrimmed(value string) bool {
	return value != "" && strings.TrimSpace(value) == value
}

func invalidUpstreamTopology(message string) error {
	return fmt.Errorf("%w: %s", ErrInvalidUpstreamTopology, message)
}

type AuditLog struct {
	ID              string
	GatewayUserID   string
	SyntheticUserID string
	Event           string
	Message         string
	RemoteIP        string
	Method          string
	Path            string
	Status          int
	ErrorKind       string
	Direction       string
	// BytesTransferred is the number of response body bytes successfully written downstream.
	BytesTransferred  int64
	DurationMS        int
	UpstreamStatus    int
	ResponseCommitted bool
	CreatedAt         time.Time
}

type PathPolicy = pathpolicy.Policy
type PathPolicyDecision = pathpolicy.Decision

// RouteRule maps a method/path/transport request to an upstream endpoint key.
type RouteRule = routepolicy.Rule

type PlaybackEvent struct {
	ID               string
	GatewayUserID    string
	SyntheticUserID  string
	ItemID           string
	ItemName         string
	Event            string
	PositionTicks    int64
	Played           *bool
	PlayedPercentage *float64
	RemoteIP         string
	CreatedAt        time.Time
}

type PlaybackState struct {
	ID                    string
	GatewayUserID         string
	SyntheticUserID       string
	ItemID                string
	ItemName              string
	ItemType              string
	SeriesID              string
	SeriesName            string
	SeasonID              string
	IndexNumber           int
	ParentIndexNumber     int
	RunTimeTicks          int64
	PlaybackPositionTicks int64
	Played                bool
	PlayedPercentage      *float64
	LastPlayedDate        *time.Time
	PlayCount             int
	IsFavorite            bool
	Likes                 *bool
	HideFromResume        bool
	Fingerprint           string
	OrphanedAt            *time.Time
	LastSeenAt            *time.Time
	UpdatedAt             time.Time
}

type PlaybackStateFilter struct {
	Played          *bool
	Favorite        *bool
	Resumable       *bool
	SeriesID        string
	SeasonID        string
	IncludeOrphaned bool
}

func (s PlaybackState) IsResumable() bool {
	return s.PlaybackPositionTicks > 0 && !s.HideFromResume && !(s.Played && isPlaybackContainer(s.ItemType))
}

type PlaybackAggregate struct {
	PlayedCount      int
	KnownItemCount   int
	TotalItemCount   int
	LastPlayedDate   *time.Time
	LastActivityDate *time.Time
}

// AddPlaybackAggregate folds one playback state into a series or season
// aggregate. Stores share it so aggregate arithmetic is defined once.
func AddPlaybackAggregate(aggregate PlaybackAggregate, state PlaybackState) PlaybackAggregate {
	if state.ItemType != "" && !strings.EqualFold(state.ItemType, "Episode") {
		return aggregate
	}
	aggregate.KnownItemCount++
	if state.Played {
		aggregate.PlayedCount++
	}
	if state.LastPlayedDate != nil && (aggregate.LastPlayedDate == nil || state.LastPlayedDate.After(*aggregate.LastPlayedDate)) {
		t := *state.LastPlayedDate
		aggregate.LastPlayedDate = &t
	}
	activity := state.UpdatedAt
	if state.LastPlayedDate != nil && state.LastPlayedDate.After(activity) {
		activity = *state.LastPlayedDate
	}
	if !activity.IsZero() && (aggregate.LastActivityDate == nil || activity.After(*aggregate.LastActivityDate)) {
		t := activity
		aggregate.LastActivityDate = &t
	}
	return aggregate
}

type PlaybackAggregates struct {
	Series  map[string]PlaybackAggregate
	Seasons map[string]PlaybackAggregate
}

type ItemChildCount struct {
	ItemID     string
	ChildCount int
	UpdatedAt  time.Time
}

type DisplayPreference struct {
	ID              string
	GatewayUserID   string
	SyntheticUserID string
	PreferenceID    string
	Client          string
	PayloadJSON     string
	UpdatedAt       time.Time
}

type GatewayUser struct {
	ID              string
	Username        string
	SyntheticUserID string
	Enabled         bool
	AuthFingerprint string `json:"-"`
}

type BackendClientIdentity struct {
	UserAgent string
	Client    string
	Device    string
	DeviceID  string
	Version   string
}

func DefaultBackendClientIdentity() BackendClientIdentity {
	return BackendClientIdentity{
		UserAgent: defaultBackendUserAgent,
		Client:    defaultBackendAuthorizationClient,
		Device:    defaultBackendAuthorizationDevice,
		Version:   defaultBackendAuthorizationVersion,
	}
}

func (i BackendClientIdentity) WithDefaults() BackendClientIdentity {
	defaults := DefaultBackendClientIdentity()
	if strings.TrimSpace(i.UserAgent) == "" {
		i.UserAgent = defaults.UserAgent
	}
	if strings.TrimSpace(i.Client) == "" {
		i.Client = defaults.Client
	}
	if strings.TrimSpace(i.Device) == "" {
		i.Device = defaults.Device
	}
	if strings.TrimSpace(i.Version) == "" {
		i.Version = defaults.Version
	}
	return i
}

type Session struct {
	GatewayTokenHash string
	GatewayUserID    string
	GatewayUsername  string
	SyntheticUserID  string
	Client           string
	Device           string
	DeviceID         string
	Version          string
	RemoteIP         string
	CreatedAt        time.Time
	ExpiresAt        time.Time
	RevokedAt        *time.Time
}

func (s *Session) Active(now time.Time) bool {
	if s == nil {
		return false
	}
	if s.RevokedAt != nil {
		return false
	}
	return s.ExpiresAt.IsZero() || now.Before(s.ExpiresAt)
}

type AuthHeader struct {
	Scheme   string
	UserID   string
	Client   string
	Device   string
	DeviceID string
	Version  string
	Token    string
	Fields   map[string]string
}
