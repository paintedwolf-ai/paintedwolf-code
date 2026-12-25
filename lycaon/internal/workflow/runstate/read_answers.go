package runstate

import (
	"errors"

	"github.com/lycaon/lycaon/internal/toolrejection"
)

// EndsRun reports whether err answers that a run is over: it does not exist, it
// ended, or its workflow is no longer available. A paused run goes on once it is
// resumed, and any other error of a read says nothing about the run.
func EndsRun(err error) bool {
	if notRunnable, ok := IsNotRunnable(err); ok {
		return notRunnable.Status.IsTerminal()
	}
	var unavailable *WorkflowVersionUnavailableError
	return errors.Is(err, ErrNotFound) || errors.As(err, &unavailable)
}

// NotWrittenError reports a change that stopped at a failed read before its
// write. Nothing was stored, so the same change may be asked for again.
type NotWrittenError struct{ Cause error }

func (e *NotWrittenError) Error() string { return e.Cause.Error() }
func (e *NotWrittenError) Unwrap() error { return e.Cause }

// NotWritten marks a failed read before a write. An answer about the run and a
// refusal are known, and stay as they are.
func NotWritten(err error) error {
	if _, notRunnable := IsNotRunnable(err); err == nil || notRunnable || EndsRun(err) || toolrejection.AsToolReject(err) != nil {
		return err
	}
	return &NotWrittenError{Cause: err}
}
