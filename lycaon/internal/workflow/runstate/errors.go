package runstate

import "errors"

var (
	ErrNotFound         = errors.New("workflow run not found")
	ErrRevisionConflict = errors.New("workflow run revision conflict")
	// ErrScaffoldUnavailable reports stored run variables that cannot be decoded.
	ErrScaffoldUnavailable = errors.New("workflow run variables unavailable")
)
