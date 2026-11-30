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

// CancellationSource classifies only wholly interrupted executions. An independent
// failure joined to a cancellation remains a failed turn.
func CancellationSource(err error) api.TurnCancellationSource {
	switch e := err.(type) {
	case Interruption:
		return e.Source
	case interface{ Unwrap() []error }:
		var source api.TurnCancellationSource
		for _, cause := range e.Unwrap() {
			child := CancellationSource(cause)
			if child == "" {
				return ""
			}
			if source == "" || child == api.TurnCancellationSourceUser {
				source = child
			}
		}
		return source
	case interface{ Unwrap() error }:
		return CancellationSource(e.Unwrap())
	}
	if errors.Is(err, ErrUserStopped) {
		return api.TurnCancellationSourceUser
	}
	if errors.Is(err, ErrStopping) || errors.Is(err, context.Canceled) {
		return api.TurnCancellationSourceHost
	}
	return ""
}

var ErrUserStopped = errors.New("turn stopped by user")
