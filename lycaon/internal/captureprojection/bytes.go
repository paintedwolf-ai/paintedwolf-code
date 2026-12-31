package captureprojection

import (
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// LimitError refuses work before a projection's declared resource envelope.
type LimitError struct {
	Resource          string
	Maximum, Observed int64
	// StreamVolume marks a limit on the screened stream's own bytes.
	StreamVolume bool
}

func (e *LimitError) Error() string {
	return fmt.Sprintf("%s: requested %d, maximum %d", e.Resource, e.Observed, e.Maximum)
}

// ScreeningLimit preserves the resource accounting of a projection refusal.
func ScreeningLimit(err error) *LimitError {
	var limit *LimitError
	if errors.As(err, &limit) {
		return limit
	}
	var stream *secretmatch.StreamLimitError
	if errors.As(err, &stream) {
		return &LimitError{Resource: stream.Resource, Maximum: stream.Maximum, Observed: stream.Observed, StreamVolume: stream.BoundsStreamVolume()}
	}
	return nil
}
