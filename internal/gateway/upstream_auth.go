package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

const (
	upstreamAuthTimeout       = 15 * time.Second
	upstreamCleanupTimeout    = 2 * time.Second
	upstreamAuthBodyLimit     = 1 << 20
	upstreamGeneratorAttempts = 4
	upstreamAuthBackoff       = 5 * time.Second
	upstreamAuthBackoffMax    = 5 * time.Minute
)

type upstreamAuthStore interface {
	LoadDefaultUpstreamRuntime(context.Context) (*domain.UpstreamRuntime, error)
	CompareAndSwapUpstreamAuth(context.Context, domain.UpstreamAuthUpdate) error
	RecordUpstreamAuthFailure(context.Context, *domain.UpstreamRuntime, time.Time, string) error
}

type upstreamAuthenticator struct {
	store          upstreamAuthStore
	client         *http.Client
	clock          func() time.Time
	deviceID       func() (string, error)
	generation     func() (string, error)
	authTimeout    time.Duration
	cleanupTimeout time.Duration
	mu             sync.Mutex
	closed         bool
	work           sync.WaitGroup
	flight         *upstreamAuthFlight
	failure        upstreamAuthFailure
	retiring       sync.Mutex
}

type upstreamAuthFlight struct {
	done      chan struct{}
	cancel    context.CancelFunc
	attempted *domain.UpstreamRuntime
	runtime   *domain.UpstreamRuntime
	err       error
}

type upstreamAuthFailure struct {
	runtime *domain.UpstreamRuntime
	err     error
	delay   time.Duration
	retryAt time.Time
}

func newUpstreamAuthenticator(store upstreamAuthStore, client *http.Client) *upstreamAuthenticator {
	if client == nil {
		client = http.DefaultClient
	}
	cloned := *client
	cloned.Jar = nil
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &upstreamAuthenticator{
		store: store, client: &cloned, clock: func() time.Time { return time.Now().UTC() },
		deviceID: newUpstreamDeviceID, generation: newUpstreamGeneration, authTimeout: upstreamAuthTimeout, cleanupTimeout: upstreamCleanupTimeout,
	}
}

func (a *upstreamAuthenticator) Ensure(ctx context.Context) (*domain.UpstreamRuntime, error) {
	return a.run(ctx, "", false)
}

func (a *upstreamAuthenticator) Refresh(ctx context.Context, failedToken string) (*domain.UpstreamRuntime, error) {
	if !isTrimmed(failedToken) {
		return nil, fmt.Errorf("%w: invalid failed upstream token", domain.ErrBadRequest)
	}
	return a.run(ctx, failedToken, true)
}

func (a *upstreamAuthenticator) run(ctx context.Context, failedToken string, refresh bool) (*domain.UpstreamRuntime, error) {
	for range 2 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		runtime, err := a.store.LoadDefaultUpstreamRuntime(ctx)
		if err != nil {
			return nil, err
		}
		if upstreamAuthSatisfied(runtime, failedToken, refresh) {
			return runtime, nil
		}
		flight := a.startFlight(ctx, failedToken, refresh)
		if flight == nil {
			return nil, context.Canceled
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-flight.done:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if flight.attempted != nil && !runtime.MatchesAuthConfiguration(flight.attempted) {
				continue
			}
			if flight.err != nil || upstreamAuthSatisfied(flight.runtime, failedToken, refresh) {
				return flight.runtime, flight.err
			}
			// A different caller intent may have led the flight. Re-evaluate from
			// storage and start one new flight only when this caller still needs it.
		}
	}
	return nil, domain.ErrUpstreamAuthConflict
}

func (a *upstreamAuthenticator) startFlight(ctx context.Context, failedToken string, refresh bool) *upstreamAuthFlight {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil
	}
	if a.flight != nil {
		return a.flight
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.authTimeout)
	flight := &upstreamAuthFlight{done: make(chan struct{}), cancel: cancel}
	a.flight = flight
	a.work.Go(func() {
		defer cancel()
		flight.runtime, flight.err = a.lead(ctx, flight, failedToken, refresh)
		a.mu.Lock()
		if flight.runtime != nil && !flight.runtime.MatchesAuthConfiguration(flight.attempted) {
			a.failure = upstreamAuthFailure{}
		}
		a.flight = nil
		close(flight.done)
		a.mu.Unlock()
	})
	return flight
}

func (a *upstreamAuthenticator) close() {
	a.mu.Lock()
	a.closed = true
	if a.flight != nil {
		a.flight.cancel()
	}
	a.mu.Unlock()
	a.work.Wait()
}

func upstreamAuthSatisfied(runtime *domain.UpstreamRuntime, failedToken string, refresh bool) bool {
	if runtime == nil || runtime.Source.AuthGenerationID == "" {
		return false
	}
	if !refresh {
		return true
	}
	return runtime.Source.BackendToken != failedToken
}

func (a *upstreamAuthenticator) lead(ctx context.Context, flight *upstreamAuthFlight, failedToken string, refresh bool) (*domain.UpstreamRuntime, error) {
	runtime, err := a.store.LoadDefaultUpstreamRuntime(ctx)
	if err != nil {
		return nil, a.leaderError(ctx, err)
	}
	flight.attempted = runtime
	if upstreamAuthSatisfied(runtime, failedToken, refresh) {
		return runtime, nil
	}
	if err := a.backoffError(runtime); err != nil {
		return nil, err
	}
	deviceID, generation, err := a.freshIdentifiers(runtime.Source)
	if err != nil {
		return nil, err
	}
	attemptedAt := a.clock().UTC()
	result, loginErr := a.login(ctx, runtime, deviceID)
	if loginErr != nil {
		a.recordFailure(runtime, attemptedAt, loginErr)
		a.cleanupInvocation(result, runtime, deviceID)
		return nil, loginErr
	}
	if result.Token == runtime.Source.BackendToken {
		err := errors.New("upstream authentication token collision")
		a.recordFailure(runtime, attemptedAt, err)
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		a.cleanupInvocation(result, runtime, deviceID)
		return nil, err
	}
	update := domain.UpstreamAuthUpdate{SourceID: runtime.Source.ID, ExpectedGenerationID: runtime.Source.AuthGenerationID, GenerationID: generation, DeviceID: deviceID, BackendUserID: result.UserID, BackendToken: result.Token, AuthenticatedAt: a.clock().UTC()}
	update.ExpectedRuntime = runtime
	if err := a.store.CompareAndSwapUpstreamAuth(ctx, update); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), a.cleanupTimeout)
		defer cancel()
		current, reloadErr := a.store.LoadDefaultUpstreamRuntime(cleanupCtx)
		if reloadErr == nil && upstreamAuthOwnershipMatches(current, update) {
			return current, nil
		}
		if reloadErr == nil {
			a.cleanupInvocationWithCurrent(cleanupCtx, result, runtime, deviceID, current)
			if errors.Is(err, domain.ErrUpstreamAuthConflict) &&
				(upstreamAuthSatisfied(current, failedToken, refresh) || current.MatchesAuthConfiguration(runtime)) {
				return current, nil
			}
		}
		return nil, a.leaderError(ctx, err)
	}
	authoritative, err := a.store.LoadDefaultUpstreamRuntime(ctx)
	if err != nil {
		return nil, a.leaderError(ctx, err)
	}
	if upstreamAuthOwnershipMatches(authoritative, update) {
		if a.retiring.TryLock() {
			a.work.Go(func() {
				defer a.retiring.Unlock()
				a.retireOld(runtime)
			})
		} else {
			a.retireOld(runtime)
		}
		return authoritative, nil
	}
	if authoritative.Source.AuthGenerationID != update.ExpectedGenerationID && authoritative.Source.AuthGenerationID != update.GenerationID {
		return authoritative, nil
	}
	return nil, errors.New("upstream authentication persistence mismatch")
}

func (a *upstreamAuthenticator) leaderError(ctx context.Context, err error) error {
	if parentErr := ctx.Err(); parentErr != nil {
		return parentErr
	}
	return err
}

func (a *upstreamAuthenticator) backoffError(runtime *domain.UpstreamRuntime) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	fail := a.failure
	if fail.err != nil && a.clock().Before(fail.retryAt) && runtime.MatchesAuthConfiguration(fail.runtime) {
		return fail.err
	}
	return nil
}

func (a *upstreamAuthenticator) recordFailure(runtime *domain.UpstreamRuntime, at time.Time, loginErr error) {
	ctx, cancel := context.WithTimeout(context.Background(), a.cleanupTimeout)
	defer cancel()
	_ = a.store.RecordUpstreamAuthFailure(ctx, runtime, at, loginErr.Error())
	a.mu.Lock()
	defer a.mu.Unlock()
	delay := upstreamAuthBackoff
	if a.failure.err != nil && runtime.MatchesAuthConfiguration(a.failure.runtime) {
		delay = min(a.failure.delay*2, upstreamAuthBackoffMax)
	}
	a.failure = upstreamAuthFailure{runtime: runtime, err: loginErr, delay: delay, retryAt: a.clock().Add(delay)}
}

func (a *upstreamAuthenticator) freshIdentifiers(source domain.UpstreamSource) (string, string, error) {
	for range upstreamGeneratorAttempts {
		deviceID, err := a.deviceID()
		if err != nil {
			return "", "", err
		}
		generation, err := a.generation()
		if err != nil {
			return "", "", err
		}
		if deviceID != source.ClientIdentity.DeviceID && generation != source.AuthGenerationID {
			return deviceID, generation, nil
		}
	}
	return "", "", errors.New("upstream authentication identifier collision")
}

type upstreamLoginResult struct {
	Token  string
	UserID string
}

func (a *upstreamAuthenticator) login(ctx context.Context, runtime *domain.UpstreamRuntime, deviceID string) (upstreamLoginResult, error) {
	var result upstreamLoginResult
	endpoint, err := runtime.DefaultEndpoint()
	if err != nil {
		return result, err
	}
	u, err := backendURL(endpoint.BaseURL, "/Users/AuthenticateByName")
	if err != nil {
		return result, errors.New("upstream authentication URL invalid")
	}
	body, _ := json.Marshal(map[string]string{"Username": runtime.Source.BackendUsername, "Pw": runtime.Source.BackendPassword})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return result, errors.New("upstream authentication request invalid")
	}
	identity := runtime.Source.ClientIdentity
	identity.DeviceID = deviceID
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", identity.UserAgent)
	req.Header.Set("X-Emby-Authorization", backendAuthHeader(identity, "", "").String())
	resp, err := a.client.Do(req)
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			err = context.DeadlineExceeded
		case errors.Is(err, context.Canceled):
			err = context.Canceled
		default:
			err = errors.New("upstream authentication request failed")
		}
		return result, a.leaderError(ctx, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, upstreamAuthBodyLimit+1))
	withinLimit := data
	if len(withinLimit) > upstreamAuthBodyLimit {
		withinLimit = withinLimit[:upstreamAuthBodyLimit]
	}
	result.Token = extractUpstreamAccessToken(withinLimit)
	if err != nil {
		return result, errors.New("upstream authentication response read failed")
	}
	if len(data) > upstreamAuthBodyLimit {
		return result, errors.New("upstream authentication response too large")
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return result, fmt.Errorf("upstream authentication status %d", resp.StatusCode)
	}
	var payload struct {
		AccessToken string `json:"AccessToken"`
		ServerID    string `json:"ServerId"`
		User        struct {
			ID string `json:"Id"`
		} `json:"User"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return result, errors.New("upstream authentication response malformed")
	}
	result.Token = payload.AccessToken
	result.UserID = payload.User.ID
	if !isTrimmed(result.Token) || !isTrimmed(result.UserID) || !isTrimmed(payload.ServerID) || payload.ServerID != runtime.Source.ServerID {
		return result, errors.New("upstream authentication response invalid")
	}
	return result, nil
}

func extractUpstreamAccessToken(data []byte) string {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return ""
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return ""
		}
		name, ok := key.(string)
		if !ok {
			return ""
		}
		if name == "AccessToken" {
			var token string
			if decoder.Decode(&token) == nil {
				return token
			}
			return ""
		}
		var ignored json.RawMessage
		if decoder.Decode(&ignored) != nil {
			return ""
		}
	}
	return ""
}

func upstreamAuthOwnershipMatches(runtime *domain.UpstreamRuntime, update domain.UpstreamAuthUpdate) bool {
	return runtime != nil && runtime.Source.ID == update.SourceID && runtime.Source.AuthGenerationID == update.GenerationID && runtime.Source.ClientIdentity.DeviceID == update.DeviceID && runtime.Source.BackendUserID == update.BackendUserID && runtime.Source.BackendToken == update.BackendToken
}

func (a *upstreamAuthenticator) cleanupInvocation(result upstreamLoginResult, runtime *domain.UpstreamRuntime, deviceID string) {
	if result.Token == "" || runtime == nil || result.Token == runtime.Source.BackendToken {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.cleanupTimeout)
	defer cancel()
	current, err := a.store.LoadDefaultUpstreamRuntime(ctx)
	if err != nil || current.Source.BackendToken == result.Token {
		return
	}
	a.cleanupInvocationWithCurrent(ctx, result, runtime, deviceID, current)
}

func (a *upstreamAuthenticator) cleanupInvocationWithCurrent(ctx context.Context, result upstreamLoginResult, runtime *domain.UpstreamRuntime, deviceID string, current *domain.UpstreamRuntime) {
	if result.Token == "" || runtime == nil || current == nil || result.Token == runtime.Source.BackendToken || current.Source.BackendToken == result.Token {
		return
	}
	endpoint, err := runtime.DefaultEndpoint()
	if err != nil {
		return
	}
	a.logout(ctx, *endpoint, runtime.Source.ClientIdentity, deviceID, result.UserID, result.Token)
}

func (a *upstreamAuthenticator) retireOld(runtime *domain.UpstreamRuntime) {
	if runtime == nil || runtime.Source.AuthGenerationID == "" || !isTrimmed(runtime.Source.BackendToken) || !isTrimmed(runtime.Source.BackendUserID) || !isTrimmed(runtime.Source.ClientIdentity.DeviceID) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.cleanupTimeout)
	defer cancel()
	current, err := a.store.LoadDefaultUpstreamRuntime(ctx)
	if err != nil || current.Source.BackendToken == runtime.Source.BackendToken {
		return
	}
	endpoint, err := runtime.DefaultEndpoint()
	if err != nil {
		return
	}
	a.logout(ctx, *endpoint, runtime.Source.ClientIdentity, runtime.Source.ClientIdentity.DeviceID, runtime.Source.BackendUserID, runtime.Source.BackendToken)
}

func (a *upstreamAuthenticator) logout(ctx context.Context, endpoint domain.UpstreamEndpoint, identity domain.BackendClientIdentity, deviceID, userID, token string) {
	if !isTrimmed(token) {
		return
	}
	u, err := backendURL(endpoint.BaseURL, "/Sessions/Logout")
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), nil)
	if err != nil {
		return
	}
	identity.DeviceID = deviceID
	req.Header.Set("User-Agent", identity.UserAgent)
	req.Header.Set("X-Emby-Token", token)
	req.Header.Set("X-Emby-Authorization", backendAuthHeader(identity, userID, token).String())
	resp, err := a.client.Do(req)
	if err == nil && resp != nil {
		resp.Body.Close()
	}
}

func newUpstreamDeviceID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08X-%04X-%04X-%04X-%012X", value[0:4], value[4:6], value[6:8], value[8:10], value[10:16]), nil
}

func newUpstreamGeneration() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(value[:]), nil
}

func isTrimmed(value string) bool {
	return value != "" && strings.TrimSpace(value) == value
}
