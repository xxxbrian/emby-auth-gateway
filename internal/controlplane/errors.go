package controlplane

import "errors"

// ErrInvalidInput identifies control-plane validation failures safe to show to an operator.
var ErrInvalidInput = errors.New("invalid input")
