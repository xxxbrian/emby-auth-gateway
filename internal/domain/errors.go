package domain

import "errors"

var (
	ErrInvalidCredentials         = errors.New("invalid credentials")
	ErrNotFound                   = errors.New("not found")
	ErrDisabled                   = errors.New("disabled")
	ErrUnauthorized               = errors.New("unauthorized")
	ErrBadRequest                 = errors.New("bad request")
	ErrUpstreamNotFound           = errors.New("upstream not found")
	ErrInvalidUpstreamTopology    = errors.New("invalid upstream topology")
	ErrUpstreamAuthConflict       = errors.New("upstream authentication conflict")
	ErrUpstreamServerInfoConflict = errors.New("upstream server info conflict")
	ErrStoreUnavailable           = errors.New("store unavailable")
)

// IsError reports whether err matches one of the shared domain sentinels.
func IsError(err error) bool {
	return errors.Is(err, ErrInvalidCredentials) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrDisabled) ||
		errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrBadRequest) || errors.Is(err, ErrUpstreamNotFound) ||
		errors.Is(err, ErrInvalidUpstreamTopology) || errors.Is(err, ErrUpstreamAuthConflict) ||
		errors.Is(err, ErrUpstreamServerInfoConflict) || errors.Is(err, ErrStoreUnavailable)
}
