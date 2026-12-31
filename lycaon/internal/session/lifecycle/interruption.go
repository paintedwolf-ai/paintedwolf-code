package lifecycle

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/pkg/api"
)

// Interruption carries attribution through the turn journal and admission callers.
type Interruption struct {
	Source api.TurnCancellationSource
	Cause  error
}

func (i Interruption) Error() string {
	return "turn stopped by " + string(i.Source) + ": " + i.Cause.Error()
}
func (i Interruption) Unwrap() error     { return i.Cause }
func (i Interruption) Is(err error) bool { return err == ErrStopping }
func (i Interruption) cancellationSource() api.TurnCancellationSource {
	return i.Source
}

// CancellationSource classifies only wholly interrupted executions. An independent
// failure joined to a cancellation remains a failed turn.
func CancellationSource(err error) api.TurnCancellationSource {
	// Inspect one node at a time so an attributed child cannot mask a sibling failure.
	if attributed, ok := err.(interface {
		cancellationSource() api.TurnCancellationSource
	}); ok {
		return attributed.cancellationSource()
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var source api.TurnCancellationSource
		for _, cause := range joined.Unwrap() {
			child := CancellationSource(cause)
			if child == "" {
				return ""
			}
			if source == "" || child == api.TurnCancellationSourceUser ||
				(child == api.TurnCancellationSourceShutdown && source != api.TurnCancellationSourceUser) {
				source = child
			}
		}
		return source
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return CancellationSource(wrapped.Unwrap())
	}
	if errors.Is(err, ErrUserStopped) {
		return api.TurnCancellationSourceUser
	}
	if errors.Is(err, ErrStopping) || errors.Is(err, context.Canceled) || errors.Is(err, ErrHostContinuation) {
		return api.TurnCancellationSourceHost
	}
	return ""
}

var ErrUserStopped = errors.New("turn stopped by user")

// ErrHostContinuation marks a turn the host intentionally paused so a
// committed workflow handoff can continue automatically.
var ErrHostContinuation = errors.New("turn paused by host for continuation")

// IsHostContinuation reports whether err is solely a host-initiated pause for
// automatic continuation. Any joined failure or user stop returns false.
func IsHostContinuation(err error) bool {
	return CancellationSource(err) == api.TurnCancellationSourceHost && errors.Is(err, ErrHostContinuation)
}
