package controlplane

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

// ErrUpstreamConflict indicates that the upstream configuration changed during reconfiguration.
var ErrUpstreamConflict = errors.New("upstream configuration changed during probe; retry setup")

// UpstreamReconfigureInput configures the singleton upstream source.
type UpstreamReconfigureInput struct {
	EmbyBaseURL                 string
	BackendUsername             string
	BackendPassword             string
	BackendUserAgent            string
	BackendAuthorizationClient  string
	BackendAuthorizationDevice  string
	BackendAuthorizationVersion string
	AllowCreate                 bool
	// Gate acquires admission after probing a change, using the caller's
	// context. On success, release receives the commit result before logout.
	Gate func(ctx context.Context) (release func(swapped bool), err error)
}

const (
	upstreamProbeTimeout = 30 * time.Second
	upstreamSwapTimeout  = 30 * time.Second
)

// UpstreamReconfigureResult holds non-secret outcomes of reconfiguration.
type UpstreamReconfigureResult struct {
	CleanupWarning string
}

func (o UpstreamReconfigureInput) identity() domain.BackendClientIdentity {
	return domain.BackendClientIdentity{
		UserAgent: o.BackendUserAgent,
		Client:    o.BackendAuthorizationClient,
		Device:    o.BackendAuthorizationDevice,
		Version:   o.BackendAuthorizationVersion,
	}.WithDefaults()
}

type upstreamChange struct {
	request                 upstreamProbeRequest
	username, password      string
	fingerprint, endpointID string
	generation              string
	replaced                upstreamToken
	allowCreate, noChange   bool
}

// ReconfigureUpstream creates or updates the singleton upstream configuration.
// An empty backend password reuses the stored password for the same base URL.
func ReconfigureUpstream(parent context.Context, app core.App, input UpstreamReconfigureInput) (result UpstreamReconfigureResult, err error) {
	ctx, cancel := context.WithTimeout(parent, upstreamProbeTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return result, err
	}
	change, err := prepareUpstreamChange(app, input)
	if err != nil {
		return result, err
	}
	if change.noChange {
		_, _, _, err := probeUpstreamPublic(ctx, newUpstreamHTTPClient(), change.request)
		return result, err
	}

	probe, baseURL, probeErr := probeUpstream(ctx, change.request, change.username, change.password)
	candidate := upstreamToken{
		baseURL: baseURL, identity: change.request.identity, deviceID: change.request.deviceID,
		userID: probe.userID, token: probe.token,
	}
	rollback := true
	defer func() {
		if rollback {
			if cleanupErr := candidate.rollback(ctx, app); cleanupErr != nil {
				err = cleanupErr
				if probeErr != nil {
					err = errors.Join(probeErr, cleanupErr)
				}
			}
		}
	}()
	if probeErr != nil {
		return result, probeErr
	}
	if err := requireInvocationToken(app, candidate.token); err != nil {
		rollback = false
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}

	var release func(bool)
	if input.Gate != nil {
		release, err = input.Gate(parent)
		if err != nil {
			return result, err
		}
		defer func() {
			if release != nil {
				release(false)
			}
		}()
		swapCtx, swapCancel := context.WithTimeout(parent, upstreamSwapTimeout)
		defer swapCancel()
		ctx = swapCtx
	}
	err = change.commit(ctx, app, baseURL, probe)
	rollback = err != nil && !isTokenOwnershipError(err)
	if release != nil {
		finish := release
		release = nil
		finish(err == nil)
	}
	if err != nil {
		return result, err
	}
	result.CleanupWarning = change.retire(ctx, app, candidate.token)
	return result, nil
}

func prepareUpstreamChange(app core.App, input UpstreamReconfigureInput) (upstreamChange, error) {
	baseURL, err := NormalizeUpstreamURL(input.EmbyBaseURL)
	if err != nil {
		return upstreamChange{}, err
	}
	if strings.TrimSpace(input.BackendUsername) == "" {
		return upstreamChange{}, fmt.Errorf("%w: backend username is required", ErrInvalidInput)
	}
	state, err := LoadUpstreamState(app)
	if err != nil {
		return upstreamChange{}, err
	}
	if state.Source == nil && !input.AllowCreate {
		return upstreamChange{}, fmt.Errorf("%w: upstream source does not exist; create is not allowed", ErrInvalidInput)
	}
	reusesStoredPassword := input.BackendPassword == ""
	if reusesStoredPassword {
		input.BackendPassword, err = resolveStoredBackendPassword(state, baseURL)
		if err != nil {
			return upstreamChange{}, err
		}
	}

	change := upstreamChange{
		username: input.BackendUsername, password: input.BackendPassword,
		fingerprint: state.Fingerprint, allowCreate: input.AllowCreate,
		request: upstreamProbeRequest{
			baseURL: baseURL, identity: input.identity(), reusesStoredPassword: reusesStoredPassword,
		},
	}
	if source := state.Source; source != nil {
		endpoint, err := defaultEndpointRecord(state.Endpoints)
		if err != nil {
			return upstreamChange{}, err
		}
		change.endpointID = endpoint.Id
		change.request.expectedServerID = source.GetString("server_id")
		change.request.deviceID = source.GetString("backend_authorization_device_id")
		if change.request.deviceID == "" {
			return upstreamChange{}, fmt.Errorf("refusing setup: stored source has no device ID")
		}
		change.noChange = completeNoop(source, endpoint, baseURL, input, change.request.identity)
		if source.GetString("auth_generation_id") != "" {
			change.replaced = upstreamToken{
				baseURL: endpoint.GetString("base_url"), deviceID: change.request.deviceID,
				userID: source.GetString("backend_user_id"), token: source.GetString("backend_token"),
				identity: domain.BackendClientIdentity{
					UserAgent: source.GetString("backend_user_agent"),
					Client:    source.GetString("backend_authorization_client"),
					Device:    source.GetString("backend_authorization_device"),
					Version:   source.GetString("backend_authorization_version"),
				}.WithDefaults(),
			}
		}
	}
	endpointID := change.endpointID
	change.request.checkRetryURL = func(candidate string) error {
		return rejectEndpointCollision(app, candidate, endpointID)
	}
	if err := rejectEndpointCollision(app, baseURL, endpointID); err != nil {
		return upstreamChange{}, err
	}
	if change.noChange {
		return change, nil
	}
	change.request.deviceID, err = newBackendDeviceID()
	if err != nil {
		return upstreamChange{}, err
	}
	change.generation, err = newAuthGenerationID()
	if err != nil {
		return upstreamChange{}, err
	}
	return change, nil
}

func (c upstreamChange) commit(ctx context.Context, app core.App, baseURL string, probe upstreamProbeResult) error {
	return app.RunInTransaction(func(tx core.App) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		current, err := LoadUpstreamState(tx)
		if err != nil {
			return err
		}
		if err := requireInvocationToken(tx, probe.token); err != nil {
			return err
		}
		if current.Fingerprint != c.fingerprint {
			return ErrUpstreamConflict
		}
		if err := rejectEndpointCollision(tx, baseURL, c.endpointID); err != nil {
			return err
		}

		source := current.Source
		var endpoint *core.Record
		if source == nil {
			if !c.allowCreate {
				return fmt.Errorf("upstream source does not exist; create is not allowed")
			}
			collection, err := tx.FindCollectionByNameOrId(UpstreamSources)
			if err != nil {
				return err
			}
			source = core.NewRecord(collection)
			endpoints, err := tx.FindCollectionByNameOrId(UpstreamEndpoints)
			if err != nil {
				return err
			}
			endpoint = core.NewRecord(endpoints)
			endpoint.Set("key", PrimaryEndpointKey)
		} else {
			endpoint, err = defaultEndpointRecord(current.Endpoints)
			if err != nil {
				return err
			}
			if source.GetString("server_id") != probe.serverID {
				return fmt.Errorf("refusing to replace stored upstream server")
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		now := time.Now().UTC()
		source.Set("key", DefaultUpstreamKey)
		source.Set("server_id", probe.serverID)
		source.Set("server_name", probe.serverName)
		source.Set("server_version", probe.version)
		source.Set("version_checked_at", now)
		source.Set("backend_username", c.username)
		source.Set("backend_password", c.password)
		source.Set("backend_user_id", probe.userID)
		source.Set("backend_token", probe.token)
		source.Set("token_updated_at", now)
		source.Set("last_login_at", now)
		source.Set("last_login_error", "")
		source.Set("backend_user_agent", c.request.identity.UserAgent)
		source.Set("backend_authorization_client", c.request.identity.Client)
		source.Set("backend_authorization_device", c.request.identity.Device)
		source.Set("backend_authorization_device_id", c.request.deviceID)
		source.Set("backend_authorization_version", c.request.identity.Version)
		source.Set("auth_generation_id", c.generation)
		if err := tx.Save(source); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		endpoint.Set("source", source.Id)
		endpoint.Set("base_url", baseURL)
		endpoint.Set("enabled", true)
		endpoint.Set("is_default", true)
		return tx.Save(endpoint)
	})
}

func (c upstreamChange) retire(ctx context.Context, app core.App, installedToken string) string {
	if c.replaced.token == "" || c.replaced.token == installedToken || requireInvocationToken(app, c.replaced.token) != nil {
		return ""
	}
	if err := c.replaced.logout(ctx); err != nil {
		return "could not log out the replaced upstream token"
	}
	return ""
}

func completeNoop(source, endpoint *core.Record, baseURL string, input UpstreamReconfigureInput, identity domain.BackendClientIdentity) bool {
	return endpoint.GetString("base_url") == baseURL &&
		source.GetString("backend_username") == input.BackendUsername &&
		source.GetString("backend_password") == input.BackendPassword &&
		source.GetString("backend_token") != "" && source.GetString("backend_user_id") != "" &&
		source.GetString("auth_generation_id") != "" && source.GetString("server_id") != "" &&
		source.GetString("backend_user_agent") == identity.UserAgent &&
		source.GetString("backend_authorization_client") == identity.Client &&
		source.GetString("backend_authorization_device") == identity.Device &&
		source.GetString("backend_authorization_version") == identity.Version
}

func newAuthGenerationID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", value), nil
}
