package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const publicInfoProbeTimeout = 10 * time.Second
const publicInfoProbeBodyLimit = 1 << 20

type publicInfoMetadata struct {
	ServerID string
	Name     string
	Version  string
}

// probeUpstreamPublic uses only the persisted client identity; it deliberately
// never carries managed-auth credentials, a user identity, or cookies.
func (s *Server) probeUpstreamPublic(ctx context.Context, runtime *UpstreamRuntime) (publicInfoMetadata, error) {
	if runtime == nil {
		return publicInfoMetadata{}, errors.New("public upstream probe unavailable")
	}
	if err := ValidateUpstreamRuntime(*runtime); err != nil {
		return publicInfoMetadata{}, errors.New("public upstream probe unavailable")
	}
	endpoint, err := runtime.DefaultEndpoint()
	if err != nil {
		return publicInfoMetadata{}, errors.New("public upstream probe unavailable")
	}
	u, err := backendURL(endpoint.BaseURL, "/System/Info/Public")
	if err != nil {
		return publicInfoMetadata{}, errors.New("public upstream probe unavailable")
	}
	probeCtx, cancel := context.WithTimeout(ctx, publicInfoProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return publicInfoMetadata{}, errors.New("public upstream probe unavailable")
	}
	identity := runtime.Source.ClientIdentity
	req.Header.Set("User-Agent", identity.UserAgent)
	req.Header.Set("X-Emby-Authorization", backendAuthHeader(identity, "", "").String())
	client := *s.client
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return publicInfoMetadata{}, errors.New("public upstream probe unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return publicInfoMetadata{}, errors.New("public upstream probe unavailable")
	}
	var body struct {
		ID         string `json:"Id"`
		ServerName string `json:"ServerName"`
		Version    string `json:"Version"`
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, publicInfoProbeBodyLimit+1))
	if err != nil || len(payload) > publicInfoProbeBodyLimit || json.Unmarshal(payload, &body) != nil || strings.TrimSpace(body.ID) == "" || body.ID != strings.TrimSpace(body.ID) {
		return publicInfoMetadata{}, errors.New("public upstream probe unavailable")
	}
	if body.ID != runtime.Source.ServerID {
		return publicInfoMetadata{}, ErrUpstreamServerInfoConflict
	}
	return publicInfoMetadata{ServerID: body.ID, Name: strings.TrimSpace(body.ServerName), Version: strings.TrimSpace(body.Version)}, nil
}

// RefreshUpstreamServerInfo refreshes only the configured singleton metadata.
// A probe error leaves authentication and ordinary proxy service untouched.
func (s *Server) RefreshUpstreamServerInfo(ctx context.Context) error {
	var refreshErr error
	runtime, err := s.store.LoadDefaultUpstreamRuntime(ctx)
	if err != nil {
		refreshErr = err
	} else if metadata, err := s.probeUpstreamPublic(ctx, runtime); err != nil {
		refreshErr = err
	} else if err := s.store.UpdateUpstreamServerInfo(ctx, UpstreamServerInfoUpdate{
		SourceID: runtime.Source.ID, ServerID: runtime.Source.ServerID, ServerName: metadata.Name, ServerVersion: metadata.Version, CheckedAt: time.Now().UTC(),
	}); err != nil {
		refreshErr = err
	}
	validationErr := s.ValidateAnonymousImageNamespace(ctx)
	if refreshErr != nil && validationErr != nil {
		return errors.Join(refreshErr, validationErr)
	}
	if refreshErr != nil {
		return refreshErr
	}
	return validationErr
}
