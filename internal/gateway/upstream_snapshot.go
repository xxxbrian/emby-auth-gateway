package gateway

import (
	"fmt"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

// upstreamRequestSnapshot is an immutable projection of one authoritative
// singleton upstream runtime, consumed by one request attempt. endpointKey
// records the key of the endpoint the request was routed to; it is set for
// the default endpoint too.
type upstreamRequestSnapshot struct {
	baseURL      string
	endpointKey  string
	sourceID     string
	generationID string
	serverID     string
	userID       string
	token        string
	identity     domain.BackendClientIdentity
}

// upstreamRequestSnapshotFromRuntime projects the runtime with the default
// (fallback) endpoint. It is used for ordinary requests and by callers that
// operate on the runtime before per-request endpoint selection.
func upstreamRequestSnapshotFromRuntime(runtime *domain.UpstreamRuntime) (upstreamRequestSnapshot, error) {
	return upstreamRequestSnapshotFromRuntimeEndpoint(runtime, "")
}

// upstreamRequestSnapshotFromRuntimeEndpoint projects the runtime with the
// given endpoint key. An empty key selects the default endpoint.
func upstreamRequestSnapshotFromRuntimeEndpoint(runtime *domain.UpstreamRuntime, endpointKey string) (upstreamRequestSnapshot, error) {
	if runtime == nil {
		return upstreamRequestSnapshot{}, fmt.Errorf("%w: missing runtime", domain.ErrInvalidUpstreamTopology)
	}
	if err := domain.ValidateUpstreamRuntime(*runtime); err != nil {
		return upstreamRequestSnapshot{}, err
	}
	if err := domain.ValidatePersistedUpstreamAuth(runtime.Source); err != nil {
		return upstreamRequestSnapshot{}, err
	}
	var endpoint *domain.UpstreamEndpoint
	if endpointKey == "" {
		endpoint, _ = runtime.DefaultEndpoint()
	} else {
		endpoint = runtime.Endpoints.EnabledByKey(endpointKey)
	}
	if endpoint == nil {
		return upstreamRequestSnapshot{}, fmt.Errorf("%w: endpoint %q unavailable", domain.ErrInvalidUpstreamTopology, endpointKey)
	}
	return upstreamRequestSnapshot{
		baseURL: endpoint.BaseURL, endpointKey: endpoint.Key,
		sourceID: runtime.Source.ID, generationID: runtime.Source.AuthGenerationID,
		serverID: runtime.Source.ServerID, userID: runtime.Source.BackendUserID, token: runtime.Source.BackendToken, identity: runtime.Source.ClientIdentity,
	}, nil
}
