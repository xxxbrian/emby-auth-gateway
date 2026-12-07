package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/xxxbrian/emby-auth-gateway/internal/domain"
)

// cleanupGraceTimeout bounds logout even after the original request is canceled.
const cleanupGraceTimeout = 2 * time.Second

type upstreamToken struct {
	baseURL, deviceID, userID, token string
	identity                         domain.BackendClientIdentity
}

type tokenOwnershipError struct{ cause error }

func (e *tokenOwnershipError) Error() string { return "upstream token ownership cannot be established" }

func (e *tokenOwnershipError) Unwrap() error { return e.cause }

func isTokenOwnershipError(err error) bool {
	var ownershipErr *tokenOwnershipError
	return errors.As(err, &ownershipErr)
}

func requireInvocationToken(app core.App, token string) error {
	if token == "" {
		return &tokenOwnershipError{}
	}
	if app == nil {
		return nil
	}
	source, err := app.FindFirstRecordByData(UpstreamSources, "key", DefaultUpstreamKey)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return &tokenOwnershipError{cause: err}
	case source.GetString("backend_token") == token:
		return &tokenOwnershipError{}
	default:
		return nil
	}
}

func (t upstreamToken) rollback(ctx context.Context, app core.App) error {
	if t.token == "" {
		return nil
	}
	if err := requireInvocationToken(app, t.token); err != nil {
		return err
	}
	_ = t.logout(ctx)
	return nil
}

func (t upstreamToken) logout(ctx context.Context) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupGraceTimeout)
	defer cancel()
	return upstreamRequest(cleanupCtx, newUpstreamHTTPClient(), http.MethodPost, upstreamURL(t.baseURL, "/Sessions/Logout"), nil, t.identity, t.deviceID, t.userID, t.token, &struct{}{}, true)
}
