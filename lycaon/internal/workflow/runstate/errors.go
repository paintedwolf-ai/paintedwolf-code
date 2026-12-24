package runstate

import "errors"

var (
	ErrNotFound         = errors.New("workflow run not found")
	ErrRevisionConflict = errors.New("workflow run revision conflict")
	// ErrVariablesDamaged reports a stored record of a run that no later read
	// makes usable.
	ErrVariablesDamaged = errors.New("workflow run variables are damaged")
)
