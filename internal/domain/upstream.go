package domain

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultBackendUserAgent            = "SenPlayer/6.1.3"
	defaultBackendAuthorizationClient  = "SenPlayer"
	defaultBackendAuthorizationDevice  = "Mac"
	defaultBackendAuthorizationVersion = "6.1.3"

	upstreamSourceIDMaxLength       = 15
	UpstreamServerIDMaxLength       = 255
	UpstreamServerNameMaxLength     = 255
	UpstreamServerVersionMaxLength  = 80
	upstreamAuthGenerationMaxLength = 128
	upstreamDeviceIDMaxLength       = 255
	UpstreamBackendUserIDMaxLength  = 80
)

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
	ID                  string
	SourceID            string
	Key                 string
	BaseURL             string
	Enabled             bool
	Default             bool
	WebSocketCapable    bool
	WebSocketProbedAt   *time.Time
	WebSocketProbeError string
}

// UpstreamEndpoints is the set of endpoints that belong to a source.
type UpstreamEndpoints []UpstreamEndpoint

func (eps UpstreamEndpoints) Default() *UpstreamEndpoint {
	for i := range eps {
		if eps[i].Default {
			return &eps[i]
		}
	}
	return nil
}

func (eps UpstreamEndpoints) ByKey(key string) *UpstreamEndpoint {
	for i := range eps {
		if eps[i].Key == key {
			return &eps[i]
		}
	}
	return nil
}

func (eps UpstreamEndpoints) Enabled() []UpstreamEndpoint {
	var out []UpstreamEndpoint
	for _, ep := range eps {
		if ep.Enabled {
			out = append(out, ep)
		}
	}
	return out
}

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

func (r *UpstreamRuntime) EndpointForKey(key string) *UpstreamEndpoint {
	if r == nil {
		return nil
	}
	return r.Endpoints.EnabledByKey(key)
}

// MatchesAuthConfiguration compares the credentials and endpoint topology used for a login.
func (r *UpstreamRuntime) MatchesAuthConfiguration(expected *UpstreamRuntime) bool {
	if r == nil || expected == nil {
		return false
	}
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
		if err := ValidatePersistedUpstreamAuth(source); err != nil {
			return err
		}
	}
	return ValidateUpstreamEndpoints(source.ID, runtime.Endpoints)
}

// ValidateUpstreamEndpoints enforces the routing topology contract:
// every endpoint references sourceID and is structurally valid, and exactly
// one enabled default endpoint exists.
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
	if strings.TrimSpace(update.SourceID) == "" || !validUpstreamGeneration(update.GenerationID) ||
		(update.ExpectedGenerationID != "" && !validUpstreamGeneration(update.ExpectedGenerationID)) ||
		update.GenerationID == update.ExpectedGenerationID || !validUpstreamDeviceID(update.DeviceID) ||
		!validUpstreamBackendUserID(update.BackendUserID) || !isTrimmed(update.BackendToken) || update.AuthenticatedAt.IsZero() {
		return fmt.Errorf("%w: invalid upstream authentication update", ErrBadRequest)
	}
	return nil
}

func ValidateUpstreamServerInfoUpdate(update UpstreamServerInfoUpdate) error {
	if !validRuneBound(update.SourceID, upstreamSourceIDMaxLength) || !validRuneBound(update.ServerID, UpstreamServerIDMaxLength) ||
		(update.ServerName != "" && !validRuneBound(update.ServerName, UpstreamServerNameMaxLength)) ||
		(update.ServerVersion != "" && !validRuneBound(update.ServerVersion, UpstreamServerVersionMaxLength)) ||
		update.CheckedAt.IsZero() {
		return fmt.Errorf("%w: invalid upstream server info update", ErrBadRequest)
	}
	return nil
}

// ValidatePersistedUpstreamAuth verifies a source carries complete managed authentication state.
func ValidatePersistedUpstreamAuth(source UpstreamSource) error {
	if !validUpstreamGeneration(source.AuthGenerationID) || !validUpstreamDeviceID(source.ClientIdentity.DeviceID) ||
		!validUpstreamBackendUserID(source.BackendUserID) || !isTrimmed(source.BackendToken) ||
		source.TokenUpdatedAt == nil || source.TokenUpdatedAt.IsZero() || source.LastLoginAt == nil || source.LastLoginAt.IsZero() {
		return invalidUpstreamTopology("incomplete managed authentication")
	}
	return nil
}

func validUpstreamGeneration(value string) bool {
	return isTrimmed(value) && len(value) <= upstreamAuthGenerationMaxLength
}
func validUpstreamDeviceID(value string) bool {
	return isTrimmed(value) && len(value) <= upstreamDeviceIDMaxLength
}
func validUpstreamBackendUserID(value string) bool {
	return isTrimmed(value) && len(value) <= UpstreamBackendUserIDMaxLength
}
func validRuneBound(value string, maxRunes int) bool {
	return isTrimmed(value) && utf8.RuneCountInString(value) <= maxRunes
}
func isTrimmed(value string) bool { return value != "" && strings.TrimSpace(value) == value }
func invalidUpstreamTopology(msg string) error {
	return fmt.Errorf("%w: %s", ErrInvalidUpstreamTopology, msg)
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

func ParseEmbyAuthHeader(value string) AuthHeader {
	value = strings.TrimSpace(value)
	if value == "" {
		return AuthHeader{Fields: map[string]string{}}
	}
	parts := strings.SplitN(value, " ", 2)
	header := AuthHeader{Scheme: parts[0], Fields: map[string]string{}}
	if len(parts) == 1 {
		return header
	}
	for _, part := range splitHeaderFields(parts[1]) {
		key, val, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		key, val = strings.TrimSpace(key), strings.Trim(strings.TrimSpace(val), `"`)
		header.Fields[key] = val
		switch strings.ToLower(key) {
		case "userid":
			header.UserID = val
		case "client":
			header.Client = val
		case "device":
			header.Device = val
		case "deviceid":
			header.DeviceID = val
		case "version":
			header.Version = val
		case "token":
			header.Token = val
		}
	}
	return header
}

func (h AuthHeader) String() string {
	scheme := h.Scheme
	if scheme == "" {
		scheme = "Emby"
	}
	fields := make(map[string]string, len(h.Fields)+6)
	for k, v := range h.Fields {
		fields[k] = v
	}
	for k, v := range map[string]string{
		"UserId": h.UserID, "Client": h.Client, "Device": h.Device,
		"DeviceId": h.DeviceID, "Version": h.Version, "Token": h.Token,
	} {
		if v != "" {
			fields[k] = v
		}
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+`="`+strings.ReplaceAll(fields[k], `"`, "")+`"`)
	}
	return scheme + " " + strings.Join(parts, ", ")
}

func splitHeaderFields(s string) []string {
	var fields []string
	var current strings.Builder
	inQuote := false
	for _, r := range s {
		switch r {
		case '"':
			inQuote = !inQuote
			current.WriteRune(r)
		case ',':
			if inQuote {
				current.WriteRune(r)
				continue
			}
			if part := strings.TrimSpace(current.String()); part != "" {
				fields = append(fields, part)
			}
			current.Reset()
		default:
			current.WriteRune(r)
		}
	}
	if part := strings.TrimSpace(current.String()); part != "" {
		fields = append(fields, part)
	}
	return fields
}
