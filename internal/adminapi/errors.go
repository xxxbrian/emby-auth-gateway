package adminapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
	"github.com/xxxbrian/emby-auth-gateway/internal/adminquery"
	"github.com/xxxbrian/emby-auth-gateway/internal/controlplane"
	"github.com/xxxbrian/emby-auth-gateway/internal/history"
)

// apiError is an admin API failure. Every error response of /admin/api/v1 is
// written from one, as {"error": code, "message": text, "data": {...}}, where
// code is a stable machine code, message is safe to show an admin, and data
// (field errors) is present only when there is some.
type apiError struct {
	Status  int
	Code    string
	Message string
	Data    map[string]any
	cause   error
}

func (e *apiError) Error() string {
	if e.cause != nil {
		return e.Message + ": " + e.cause.Error()
	}
	return e.Message
}

func (e *apiError) Unwrap() error { return e.cause }

func newAPIError(status int, code, message string) *apiError {
	return &apiError{Status: status, Code: code, Message: message}
}

type errorBody struct {
	Error   string         `json:"error"`
	Message string         `json:"message"`
	Data    map[string]any `json:"data,omitempty"`
}

// errorEnvelope is the outermost admin API middleware. Handlers and the auth
// wrappers only return errors; this writes each one as the envelope. The
// error is still returned so request logging keeps its details; PocketBase
// writes nothing more once a response exists.
func errorEnvelope(e *core.RequestEvent) error {
	err := e.Next()
	if err == nil || e.Written() {
		return err
	}
	responseErr := err
	if callerErr := e.Request.Context().Err(); callerErr != nil && errors.Is(err, controlplane.ErrUpstreamProbe) {
		responseErr = callerErr
	}
	ae := classify(responseErr)
	e.Response.Header().Set("Content-Type", "application/json")
	e.Response.WriteHeader(ae.Status)
	if e.Request.Method != http.MethodHead {
		_ = json.NewEncoder(e.Response).Encode(errorBody{Error: ae.Code, Message: ae.Message, Data: ae.Data})
	}
	return err
}

// classify maps any handler error to its status and code: an apiError as is,
// then known sentinels, then PocketBase's own API errors by status. Anything
// else is an unexpected failure (500) whose details stay in the server log.
func classify(err error) *apiError {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae
	}
	if ae := sentinelError(err); ae != nil {
		return ae
	}
	var pe *router.ApiError
	if errors.As(err, &pe) {
		out := &apiError{Status: pe.Status, Code: codeForStatus(pe.Status), Message: pe.Message, cause: err}
		if len(pe.Data) > 0 {
			out.Data = pe.Data
		}
		return out
	}
	if data := router.NewBadRequestError("", err).Data; len(data) > 0 {
		return &apiError{Status: http.StatusBadRequest, Code: "invalid_request", Message: "Validation failed", Data: data, cause: err}
	}
	return &apiError{Status: http.StatusInternalServerError, Code: "internal_error", Message: "Internal error", cause: err}
}

// sentinelError classifies the domain errors shared by the admin routes; nil
// means err carries none of them.
func sentinelError(err error) *apiError {
	switch {
	case errors.Is(err, controlplane.ErrUpstreamProbe):
		return &apiError{Status: http.StatusBadGateway, Code: "upstream_probe_failed", Message: "Upstream probe failed", cause: err}
	case errors.Is(err, context.DeadlineExceeded):
		return &apiError{Status: http.StatusServiceUnavailable, Code: "query_timeout", Message: "Query timed out", cause: err}
	case errors.Is(err, context.Canceled):
		return &apiError{Status: http.StatusServiceUnavailable, Code: "request_canceled", Message: "Request canceled", cause: err}
	case errors.Is(err, adminquery.ErrRecordNotFound), errors.Is(err, history.ErrNotFound), errors.Is(err, sql.ErrNoRows):
		return &apiError{Status: http.StatusNotFound, Code: "not_found", Message: "Record not found", cause: err}
	case errors.Is(err, adminquery.ErrInvalidQuery):
		return &apiError{Status: http.StatusBadRequest, Code: "invalid_query", Message: err.Error(), cause: err}
	case errors.Is(err, history.ErrInvalidRange):
		return &apiError{Status: http.StatusBadRequest, Code: "invalid_range", Message: "Invalid time range", cause: err}
	case errors.Is(err, history.ErrInvalidCursor):
		return &apiError{Status: http.StatusBadRequest, Code: "invalid_cursor", Message: "Invalid cursor", cause: err}
	case errors.Is(err, controlplane.ErrUserExists):
		return &apiError{Status: http.StatusConflict, Code: "user_exists", Message: "User already exists", cause: err}
	case errors.Is(err, controlplane.ErrInvalidSyntheticUserID):
		return &apiError{Status: http.StatusBadRequest, Code: "invalid_synthetic_user_id", Message: err.Error(), cause: err}
	case errors.Is(err, controlplane.ErrPolicyConflict):
		return &apiError{Status: http.StatusConflict, Code: "policy_conflict", Message: "Policy was modified; reload and retry", cause: err}
	case errors.Is(err, controlplane.ErrRuleConflict):
		return &apiError{Status: http.StatusConflict, Code: "rule_conflict", Message: "Route rule was modified; reload and retry", cause: err}
	case errors.Is(err, controlplane.ErrEndpointConflict):
		return &apiError{Status: http.StatusConflict, Code: "endpoint_conflict", Message: "Endpoint was modified; reload and retry", cause: err}
	case errors.Is(err, controlplane.ErrUpstreamConflict):
		return &apiError{Status: http.StatusConflict, Code: "upstream_conflict", Message: controlplane.ErrUpstreamConflict.Error(), cause: err}
	case errors.Is(err, controlplane.ErrEndpointInvalid):
		return &apiError{Status: http.StatusBadRequest, Code: "invalid_endpoint", Message: err.Error(), cause: err}
	case errors.Is(err, controlplane.ErrInvalidInput):
		return &apiError{Status: http.StatusBadRequest, Code: "invalid_request", Message: err.Error(), cause: err}
	}
	return nil
}

func badRequest(code, message string) error {
	return newAPIError(http.StatusBadRequest, code, message)
}

var errEnabledRequired = badRequest("enabled_required", "enabled is required")

// enabledOnCreate reads an optional enabled flag of a create body: omitted
// means enabled.
func enabledOnCreate(v *bool) bool {
	return v == nil || *v
}

// enabledOnReplace reads the enabled flag of a PUT body. PUT replaces the
// whole resource, so a missing flag is an error instead of silently
// re-enabling or disabling the row.
func enabledOnReplace(v *bool) (bool, error) {
	if v == nil {
		return false, errEnabledRequired
	}
	return *v, nil
}

// parseUpdatedToken reads the optional optimistic-concurrency token of a PUT
// body: the resource's updated timestamp as last listed (RFC 3339).
func parseUpdatedToken(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, badRequest("invalid_updated", "updated must be RFC 3339")
	}
	return t.UTC(), nil
}

func codeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusConflict:
		return "conflict"
	case http.StatusRequestEntityTooLarge:
		return "too_large"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusServiceUnavailable:
		return "unavailable"
	}
	if status >= 500 {
		return "internal_error"
	}
	return "invalid_request"
}
