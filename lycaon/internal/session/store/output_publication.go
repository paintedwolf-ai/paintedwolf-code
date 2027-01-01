package store

import (
	"context"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/descriptors"
)

// outputStagingError retains the cause without embedding private storage paths in turn errors.
type outputStagingError struct{ err error }

func (e *outputStagingError) UnpublishedModelOutput() bool { return true }

func (e *outputStagingError) Unwrap() error { return e.err }
func (e *outputStagingError) Error() string {
	switch descriptors.Classify(e.err) {
	case descriptors.ProcessLimit:
		return "Provider completed. The host reached its open-file limit before it could save the model output."
	case descriptors.SystemLimit:
		return "Provider completed. The system reached its open-file limit before the host could save the model output."
	default:
		return "Provider completed. The host could not save the model output."
	}
}

// acquireTurnWriter makes the caller the one turn that saves. It reserves every
// critical slot, so it works as a lock rather than a count. A turn waits for the
// ones before it until its own context ends.
func acquireTurnWriter(ctx context.Context) (*descriptors.Lease, error) {
	return descriptors.Process().Acquire(ctx, descriptors.Critical, descriptors.CriticalSlots)
}

// Retry only the failed publication while the original gated output is still owned by the caller.
func publishModelOutput(ctx context.Context, out ModelOutput, publish func(context.Context, ModelOutput) (ModelOutput, error)) (ModelOutput, error) {
	var lastErr error
	for _, delay := range [...]time.Duration{0, 25 * time.Millisecond, 100 * time.Millisecond} {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ModelOutput{}, ctx.Err()
			case <-timer.C:
			}
		}
		lease, err := acquireTurnWriter(ctx)
		if err != nil {
			if lastErr != nil {
				return ModelOutput{}, lastErr
			}
			return ModelOutput{}, err
		}
		result, err := func() (ModelOutput, error) { defer lease.Release(); return publish(ctx, out) }()
		if err == nil {
			return result, nil
		}
		var stage *outputStagingError
		if !errors.As(err, &stage) || descriptors.Process().NoteError(err) == descriptors.NoLimit {
			return ModelOutput{}, err
		}
		lastErr = err
	}
	return ModelOutput{}, lastErr
}
