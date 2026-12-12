package gateway

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

type AnonymousImageNamespaceErrorKind uint8

const (
	AnonymousImageNamespaceStaticError AnonymousImageNamespaceErrorKind = iota + 1
	AnonymousImageNamespaceMismatchError
	AnonymousImageNamespaceTransientError
)

type AnonymousImageNamespaceError struct {
	Kind AnonymousImageNamespaceErrorKind
	// Err is the redacted message; Error returns only this text.
	Err error
	// Cause is the original store or probe error, exposed through Unwrap so
	// errors.Is can still classify it without printing internal detail.
	Cause error
}

func (e *AnonymousImageNamespaceError) Error() string { return e.Err.Error() }

func (e *AnonymousImageNamespaceError) Unwrap() []error { return []error{e.Err, e.Cause} }

const anonymousImageNamespaceMaxAge = 2 * time.Hour

type AnonymousImageOrigin struct {
	BaseURL         string
	ClientIdentity  domain.BackendClientIdentity
	BackendServerID string
}
type anonymousImageNamespaceKey struct{ sourceID, serverID, endpointID, baseURL, userAgent, client, device, deviceID, version string }
type anonymousImageNamespaceSnapshot struct {
	origin      AnonymousImageOrigin
	key         anonymousImageNamespaceKey
	validatedAt time.Time
	available   bool
	diagnostic  string
}
type anonymousImageNamespaceState struct {
	mu         sync.RWMutex
	validateMu sync.Mutex
	snapshot   anonymousImageNamespaceSnapshot
}

func anonymousImageNamespaceKeyFor(runtime *domain.UpstreamRuntime) (anonymousImageNamespaceKey, error) {
	if runtime == nil || domain.ValidateUpstreamRuntime(*runtime) != nil {
		return anonymousImageNamespaceKey{}, errors.New("invalid singleton upstream topology")
	}
	endpoint, err := runtime.DefaultEndpoint()
	if err != nil {
		return anonymousImageNamespaceKey{}, errors.New("invalid singleton upstream topology")
	}
	i := runtime.Source.ClientIdentity
	return anonymousImageNamespaceKey{runtime.Source.ID, runtime.Source.ServerID, endpoint.ID, endpoint.BaseURL, i.UserAgent, i.Client, i.Device, i.DeviceID, i.Version}, nil
}
func anonymousImageOriginFor(runtime *domain.UpstreamRuntime) AnonymousImageOrigin {
	endpoint, err := runtime.DefaultEndpoint()
	if err != nil {
		return AnonymousImageOrigin{}
	}
	return AnonymousImageOrigin{BaseURL: endpoint.BaseURL, ClientIdentity: runtime.Source.ClientIdentity, BackendServerID: runtime.Source.ServerID}
}

// ValidateAnonymousImageNamespace probes the active endpoint and records the
// namespace an anonymous image request may use. Failures keep their original
// cause available to errors.Is behind a redacted message.
func (s *Server) ValidateAnonymousImageNamespace(ctx context.Context) error {
	s.anonymousImages.validateMu.Lock()
	defer s.anonymousImages.validateMu.Unlock()
	runtime, err := s.upstream.LoadDefaultUpstreamRuntime(ctx)
	if err != nil {
		return s.setAnonymousImageNamespaceFailure(AnonymousImageNamespaceStaticError, "anonymous image singleton topology unavailable", err)
	}
	key, err := anonymousImageNamespaceKeyFor(runtime)
	if err != nil {
		return s.setAnonymousImageNamespaceFailure(AnonymousImageNamespaceStaticError, "anonymous image singleton topology invalid", err)
	}
	if _, err := s.probeUpstreamPublic(ctx, runtime); err != nil {
		return s.setAnonymousImageNamespaceFailure(anonymousImageNamespaceFailureKind(err), anonymousImageNamespaceProbeMessage(err), err)
	}
	return s.recordAnonymousImageNamespace(ctx, key)
}

// recordAnonymousImageNamespace stores the validated snapshot after the caller
// probed runtime for the matching key. The reload catches a singleton change
// that landed between the probe and this call.
func (s *Server) recordAnonymousImageNamespace(ctx context.Context, key anonymousImageNamespaceKey) error {
	current, err := s.upstream.LoadDefaultUpstreamRuntime(ctx)
	if err != nil {
		return s.setAnonymousImageNamespaceFailure(AnonymousImageNamespaceTransientError, "anonymous image singleton changed during validation", err)
	}
	currentKey, err := anonymousImageNamespaceKeyFor(current)
	if err != nil || currentKey != key {
		return s.setAnonymousImageNamespaceFailure(AnonymousImageNamespaceTransientError, "anonymous image singleton changed during validation", err)
	}
	s.setAnonymousImageNamespaceSnapshot(anonymousImageNamespaceSnapshot{origin: anonymousImageOriginFor(current), key: key, validatedAt: s.anonymousImageNow().UTC(), available: true, diagnostic: "available"})
	return nil
}

// anonymousImageNamespaceFailureKind classifies a public probe failure. A wrong
// server ID is a mismatch, because the configured topology is intact but the
// endpoint answers for a different server.
func anonymousImageNamespaceFailureKind(err error) AnonymousImageNamespaceErrorKind {
	if errors.Is(err, domain.ErrUpstreamServerInfoConflict) {
		return AnonymousImageNamespaceMismatchError
	}
	return AnonymousImageNamespaceTransientError
}

// anonymousImageNamespaceProbeMessage keeps the mismatch and generic probe
// failures distinguishable in the redacted diagnostic.
func anonymousImageNamespaceProbeMessage(err error) string {
	if errors.Is(err, domain.ErrUpstreamServerInfoConflict) {
		return "anonymous image backend server identity mismatch"
	}
	return "anonymous image active endpoint probe unavailable"
}

// setAnonymousImageNamespaceFailure clears the snapshot and reports a failure
// with the original cause attached, so callers keep errors.Is on the
// underlying store or probe error while the logged text stays redacted.
func (s *Server) setAnonymousImageNamespaceFailure(kind AnonymousImageNamespaceErrorKind, message string, cause error) error {
	s.setAnonymousImageNamespaceSnapshot(anonymousImageNamespaceSnapshot{diagnostic: message})
	return &AnonymousImageNamespaceError{Kind: kind, Err: errors.New(message), Cause: cause}
}
func (s *Server) setAnonymousImageNamespaceSnapshot(snapshot anonymousImageNamespaceSnapshot) {
	s.anonymousImages.mu.Lock()
	s.anonymousImages.snapshot = snapshot
	s.anonymousImages.mu.Unlock()
}
func (s *Server) ValidatedAnonymousImageOrigin(ctx context.Context) (AnonymousImageOrigin, bool) {
	s.anonymousImages.mu.RLock()
	snapshot := s.anonymousImages.snapshot
	s.anonymousImages.mu.RUnlock()
	if !snapshot.available || s.anonymousImageNow().Sub(snapshot.validatedAt) > anonymousImageNamespaceMaxAge {
		return AnonymousImageOrigin{}, false
	}
	runtime, err := s.upstream.LoadDefaultUpstreamRuntime(ctx)
	if err != nil {
		return AnonymousImageOrigin{}, false
	}
	key, err := anonymousImageNamespaceKeyFor(runtime)
	if err != nil || key != snapshot.key {
		return AnonymousImageOrigin{}, false
	}
	return snapshot.origin, true
}
